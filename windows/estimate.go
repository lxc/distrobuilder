package windows

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/lxc/distrobuilder/v3/shared"
)

// registryHives are the registry hives that driver injection rewrites in each image.
var registryHives = []string{"DRIVERS", "SYSTEM", "SOFTWARE"}

var (
	wimDirPathRegex = regexp.MustCompile(`^Full Path\s*=\s*"(.*)"$`)
	wimDirSizeRegex = regexp.MustCompile(`^Uncompressed size\s*=\s*(\d+) bytes$`)
)

// DefaultHiveHeadroom is the per-image allowance for registry hives growing when driver keys are added.
const DefaultHiveHeadroom int64 = 1024 * 1024

// EstimateWimInjectionSize returns the number of bytes written when injecting the drivers at driverPath into every image of wimFile.
// It counts every file written uncompressed, without the deduplication or compression applied by the WIM format.
// The Registry hives are counted at their initial size plus a per-image headroom, as the pre-injection hives can remain dereferenced.
// If headroom is 0, 1MiB is used.
func (r *RepackUtil) EstimateWimInjectionSize(wimFile string, info WimInfo, driverPath string, headroom int64) (int64, error) {
	if headroom < 0 {
		return 0, fmt.Errorf("Supplied headroom %d must be 0 or greater", headroom)
	}

	imageHeadroom := DefaultHiveHeadroom
	if headroom > 0 {
		imageHeadroom = headroom
	}

	driverSize, err := r.driverInjectionSize(driverPath, true)
	if err != nil {
		return 0, err
	}

	var total int64
	for idx := 1; idx <= info.ImageCount(); idx++ {
		hiveSize, err := r.wimHiveSize(wimFile, idx, imageHeadroom)
		if err != nil {
			return 0, err
		}

		total += driverSize + hiveSize
	}

	return total, nil
}

// driverInjectionSize returns the number of bytes copied when injecting the drivers at driverPath.
func (r *RepackUtil) driverInjectionSize(driverPath string, skipDebugSymbols bool) (int64, error) {
	dirs := map[string]string{}
	for _, name := range []string{"inf", "config", "drivers", "filerepository", "system32", "syswow64"} {
		dirs[name] = name
	}

	// Instead of copying files to a destination, just tally their sizes.
	var total int64
	countFile := func(src string, dst string) error {
		fi, err := os.Stat(src)
		if err != nil {
			return err
		}

		total += fi.Size()
		return nil
	}

	for driverName, driverInfo := range Drivers {
		sourceDir := filepath.Join(driverPath, driverName, r.windowsVersion, r.windowsArchitecture)
		_, _, err := r.copyDriverFiles("", dirs, driverName, driverInfo, sourceDir, skipDebugSymbols, countFile)
		if err != nil {
			return 0, err
		}
	}

	return total, nil
}

// wimHiveSize returns the combined size of the registry hives in the given image, as they are before injection, plus headroom.
// Injection rewrites each hive whole, so the full hive is written again rather than only the added keys.
// The sizes are read before any keys are added, so headroom covers the hives growing to hold them.
func (r *RepackUtil) wimHiveSize(wimFile string, index int, headroom int64) (int64, error) {
	var buf bytes.Buffer
	ctx, _ := r.commandOutput(r.ctx, nil, nil)
	ctx = context.WithValue(ctx, shared.ContextKeyEnviron, []string{"WIMLIB_IMAGEX_IGNORE_CASE=1"})
	err := shared.RunCommand(ctx, nil, &buf, "wimlib-imagex", "dir", wimFile, strconv.Itoa(index), "--path=/Windows/System32/config", "--detailed")
	if err != nil {
		return 0, fmt.Errorf("Failed to list registry hives in index %d of %q: %w", index, wimFile, err)
	}

	sizes, err := parseWimDirSizes(&buf)
	if err != nil {
		return 0, err
	}

	total := headroom
	for path, size := range sizes {
		if slices.ContainsFunc(registryHives, func(hive string) bool { return strings.EqualFold(filepath.Base(path), hive) }) {
			total += size
		}
	}

	return total, nil
}

// parseWimDirSizes parses `wimlib-imagex dir --detailed` output into a map of path to uncompressed size.
func parseWimDirSizes(r *bytes.Buffer) (map[string]int64, error) {
	sizes := map[string]int64{}
	path := ""
	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		m := wimDirPathRegex.FindStringSubmatch(line)
		if m != nil {
			path = m[1]
			continue
		}

		m = wimDirSizeRegex.FindStringSubmatch(line)
		if m != nil && path != "" {
			size, err := strconv.ParseInt(m[1], 10, 64)
			if err != nil {
				return nil, fmt.Errorf("Failed to parse size %q: %w", m[1], err)
			}

			sizes[path] = size
			path = ""
		}
	}

	return sizes, scanner.Err()
}
