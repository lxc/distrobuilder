package windows

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Microsoft/go-winio/pkg/guid"
	"github.com/flosch/pongo2/v6"
	incus "github.com/lxc/incus/v7/shared/util"
	"github.com/sirupsen/logrus"

	"github.com/lxc/distrobuilder/v3/shared"
)

type RepackUtil struct {
	cacheDir            string
	ctx                 context.Context
	logger              *logrus.Logger
	windowsVersion      string
	windowsArchitecture string
	stdout              io.Writer
	stderr              io.Writer
}

// NewRepackUtil returns a new RepackUtil object.
func NewRepackUtil(cacheDir string, ctx context.Context, logger *logrus.Logger) RepackUtil {
	return RepackUtil{
		cacheDir: cacheDir,
		ctx:      ctx,
		logger:   logger,
	}
}

// SetWindowsVersionArchitecture is a helper function for setting the specific Windows version and architecture.
func (r *RepackUtil) SetWindowsVersionArchitecture(windowsVersion string, windowsArchitecture string) {
	r.windowsVersion = windowsVersion
	r.windowsArchitecture = windowsArchitecture
}

// SetOutput sets where the output of external commands is written, defaulting to the process's own stdout and stderr when nil.
// Passing the same writer for both merges the two streams.
func (r *RepackUtil) SetOutput(stdout io.Writer, stderr io.Writer) {
	r.stdout = stdout
	r.stderr = stderr
}

// teeWriter combines two optional writers, returning nil when both are nil.
func teeWriter(a io.Writer, b io.Writer) io.Writer {
	if a == nil {
		return b
	}

	if b == nil {
		return a
	}

	return io.MultiWriter(a, b)
}

// lockedWriter serializes writes that share a mutex.
type lockedWriter struct {
	mu *sync.Mutex
	w  io.Writer
}

// Write writes p to the underlying writer while holding the shared mutex.
func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	return l.w.Write(p)
}

// commandOutput returns ctx and a stdout writer which send command output to the configured writers, and to stdoutCapture and stderrCapture when set.
// A nil stdout writer and an unchanged ctx leave the command on the process's own stdout and stderr.
func (r *RepackUtil) commandOutput(ctx context.Context, stdoutCapture io.Writer, stderrCapture io.Writer) (context.Context, io.Writer) {
	// Both streams are copied concurrently and may share writers, so serialize their writes.
	mu := &sync.Mutex{}
	lock := func(w io.Writer) io.Writer {
		if w == nil {
			return nil
		}

		return &lockedWriter{mu: mu, w: w}
	}

	stdout := lock(teeWriter(stdoutCapture, r.stdout))
	stderr := lock(teeWriter(stderrCapture, r.stderr))
	if stderr != nil {
		ctx = context.WithValue(ctx, shared.ContextKeyStderr, stderr)
	}

	return ctx, stdout
}

// GetWimInfo returns information about the specified wim file.
func (r *RepackUtil) GetWimInfo(wimFile string) (WimInfo, error) {
	wimName := filepath.Base(wimFile)
	var buf bytes.Buffer
	ctx, stdout := r.commandOutput(r.ctx, &buf, nil)
	err := shared.RunCommand(ctx, nil, stdout, "wimlib-imagex", "info", wimFile)
	if err != nil {
		return nil, fmt.Errorf("Failed to retrieve wim %q information: %w", wimName, err)
	}

	info, err := ParseWimInfo(&buf)
	if err != nil {
		return nil, fmt.Errorf("Failed to parse wim info %s: %w", wimFile, err)
	}

	return info, nil
}

// InjectDriversIntoWim will inject drivers into the specified wim file.
func (r *RepackUtil) InjectDriversIntoWim(wimFile string, info WimInfo, driverPath string) error {
	wimName := filepath.Base(wimFile)
	// Injects the drivers
	for idx := 1; idx <= info.ImageCount(); idx++ {
		name := info.Name(idx)
		err := r.modifyWimIndex(wimFile, idx, name, driverPath)
		if err != nil {
			return fmt.Errorf("Failed to modify index %d=%s of %q: %w", idx, name, wimName, err)
		}
	}

	return nil
}

// toWindowsFiletime converts a time to a Windows FILETIME (100-ns ticks since
// 1601-01-01 UTC).
func toWindowsFiletime(t time.Time) uint64 {
	const epochDiff = 11644473600 // seconds between 1601-01-01 and 1970-01-01
	secs := uint64(t.Unix() + epochDiff)
	return secs*10000000 + uint64(t.Nanosecond()/100)
}

func getKeysFromINF(inf []byte, tag string, keys ...string) map[string]string {
	results := make(map[string]string, len(keys))
	scanner := bufio.NewScanner(bytes.NewReader(inf))
	var foundVersion bool
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(strings.ToLower(line), strings.ToLower(tag)) && !foundVersion {
			foundVersion = true
			continue
		}

		if strings.HasPrefix(line, "[") && foundVersion {
			break
		}

		if foundVersion {
			for _, key := range keys {
				parts := strings.SplitN(line, "=", 2)
				if results[key] != "" || len(parts) != 2 || slices.Contains(parts, "") {
					continue
				}

				if strings.EqualFold(strings.TrimSpace(parts[0]), key) {
					results[key] = strings.TrimSpace(parts[1])
					break
				}
			}
		}
	}

	return results
}

// GetDriverVersion parses the inf file at the given path to produce a hex string representing the Version key at 'hklm/system/driverdatabase/driverpackages/<driver>'.
func (r *RepackUtil) GetDriverVersion(infPath string) (string, error) {
	inf, err := os.ReadFile(infPath)
	if err != nil {
		return "", err
	}

	values := getKeysFromINF(inf, "[Version]", "ClassGUID", "DriverVer")
	if values["ClassGUID"] == "" || values["DriverVer"] == "" {
		return "", fmt.Errorf("Failed to derive version keys from inf %q", infPath)
	}

	// "MM/DD/YYYY,a.b.c.d".
	parts := strings.SplitN(values["DriverVer"], ",", 2)
	if len(parts) != 2 {
		return "", fmt.Errorf("Driver version from INF %q has unexpected format: %q", infPath, values["DriverVer"])
	}

	versionParts := strings.SplitN(strings.TrimSpace(parts[1]), ".", 4)
	if len(versionParts) != 4 {
		return "", fmt.Errorf("Driver version from INF %q has unexpected version format: %q", infPath, values["DriverVer"])
	}

	verUint := [4]uint64{}
	for i, v := range versionParts {
		verUint[i], err = strconv.ParseUint(strings.TrimSpace(v), 10, 16)
		if err != nil {
			return "", fmt.Errorf("Driver version from INF %q has unexpected version number format: %q: %w", infPath, values["DriverVer"], err)
		}
	}

	t, err := time.Parse("1/2/2006", parts[0])
	if err != nil {
		return "", fmt.Errorf("Driver version from INF %q has unexpected date %q: %w", infPath, values["DriverVer"], err)
	}

	classGUID, err := guid.FromString(strings.Trim(strings.TrimSpace(values["ClassGUID"]), "{}"))
	if err != nil {
		return "", fmt.Errorf("Driver version from INF %q has unexpected class GUID formwat: %q: %w", infPath, values["DriverVer"], err)
	}

	header := []byte{0x00, 0xFF, 0x09, 0x00, 0x00, 0x00, 0x00, 0x00}
	footer := make([]byte, 8)
	timeBytes := binary.LittleEndian.AppendUint64(make([]byte, 0, 8), toWindowsFiletime(t))
	classGUIDBytes := classGUID.ToWindowsArray()
	versionBytes := make([]byte, 0, 8)
	for _, v := range slices.Backward(verUint[:]) {
		versionBytes = binary.LittleEndian.AppendUint16(versionBytes, uint16(v))
	}

	parts = make([]string, 0, len(header)+len(classGUIDBytes)+len(timeBytes)+len(versionBytes)+len(footer))
	for _, bs := range [][]byte{header, classGUIDBytes[:], timeBytes, versionBytes, footer} {
		for _, b := range bs {
			parts = append(parts, fmt.Sprintf("%02x", b))
		}
	}

	return strings.Join(parts, ","), nil
}

// InjectDrivers injects drivers from driverPath into the windowsRootPath.
func (r *RepackUtil) InjectDrivers(windowsRootPath string, driverPath string) error {
	return r.injectDrivers(windowsRootPath, driverPath, false)
}

func (r *RepackUtil) injectDrivers(windowsRootPath string, driverPath string, skipDebugSymbols bool) error {
	dirs, err := r.getWindowsDirectories(windowsRootPath)
	if err != nil {
		return fmt.Errorf("Failed to get required Windows directories under path '%s': %w", windowsRootPath, err)
	}

	logger := r.logger

	copyFile := func(src string, dst string) error {
		err := os.MkdirAll(filepath.Dir(dst), 0o755)
		if err != nil {
			return err
		}

		return shared.Copy(src, dst)
	}

	driversRegistry := "Windows Registry Editor Version 5.00"
	systemRegistry := "Windows Registry Editor Version 5.00"
	softwareRegistry := "Windows Registry Editor Version 5.00"
	for driverName, driverInfo := range Drivers {
		logger.WithField("driver", driverName).Debug("Injecting driver")
		sourceDir := filepath.Join(driverPath, driverName, r.windowsVersion, r.windowsArchitecture)
		infSource, infFilename, err := r.copyDriverFiles(windowsRootPath, dirs, driverName, driverInfo, sourceDir, skipDebugSymbols, copyFile)
		if err != nil {
			return err
		}

		switch r.windowsVersion {
		case "2k3", "xp":
			// Clear existing driver install logs for debugging purposes.
			winDir := filepath.Dir(dirs["inf"])
			_ = shared.Copy(filepath.Join(winDir, "setupapi.log"), filepath.Join(winDir, "setupapi.log.old"))
			_ = os.Remove(filepath.Join(winDir, "setupapi.log"))
		}

		if infFilename == "" {
			logger.WithFields(logrus.Fields{"driver": driverName, "version": r.windowsVersion}).Warn("Skipping driver not supported by Windows version")
			continue
		}

		driverVersion, err := r.GetDriverVersion(infSource)
		if err != nil {
			return err
		}

		classGuid, err := ParseDriverClassGuid(driverName, filepath.Join(dirs["inf"], infFilename))
		if err != nil {
			return err
		}

		ctx := pongo2.Context{
			"infFile":       infFilename,
			"packageName":   driverInfo.PackageName,
			"driverName":    driverName,
			"classGuid":     classGuid,
			"driverVersion": driverVersion,
		}

		// Update Windows DRIVERS registry
		if driverInfo.DriversRegistry != "" {
			tpl, err := pongo2.FromString(driverInfo.DriversRegistry)
			if err != nil {
				return fmt.Errorf("Failed to parse template for driver %q: %w", driverName, err)
			}

			out, err := tpl.Execute(ctx)
			if err != nil {
				return fmt.Errorf("Failed to render template for driver %q: %w", driverName, err)
			}

			driversRegistry = fmt.Sprintf("%s\n\n%s", driversRegistry, out)
		}

		// Update Windows SYSTEM registry
		if driverInfo.SystemRegistry != "" {
			tpl, err := pongo2.FromString(driverInfo.SystemRegistry)
			if err != nil {
				return fmt.Errorf("Failed to parse template for driver %q: %w", driverName, err)
			}

			out, err := tpl.Execute(ctx)
			if err != nil {
				return fmt.Errorf("Failed to render template for driver %q: %w", driverName, err)
			}

			systemRegistry = fmt.Sprintf("%s\n\n%s", systemRegistry, out)
		}

		if slices.Contains(LegacyWindowsVersions, r.windowsVersion) {
			if driverInfo.SystemRegistryLegacy != "" {
				tpl, err := pongo2.FromString(driverInfo.SystemRegistryLegacy)
				if err != nil {
					return fmt.Errorf("Failed to parse template for driver %q: %w", driverName, err)
				}

				out, err := tpl.Execute(ctx)
				if err != nil {
					return fmt.Errorf("Failed to render template for driver %q: %w", driverName, err)
				}

				systemRegistry = fmt.Sprintf("%s\n\n%s", systemRegistry, out)
			}
		} else if driverInfo.SystemRegistryDrivers != "" {
			tpl, err := pongo2.FromString(driverInfo.SystemRegistryDrivers)
			if err != nil {
				return fmt.Errorf("Failed to parse template for driver %q: %w", driverName, err)
			}

			out, err := tpl.Execute(ctx)
			if err != nil {
				return fmt.Errorf("Failed to render template for driver %q: %w", driverName, err)
			}

			systemRegistry = fmt.Sprintf("%s\n\n%s", systemRegistry, out)
		}

		// Update Windows SOFTWARE registry
		if driverInfo.SoftwareRegistry != "" {
			tpl, err := pongo2.FromString(driverInfo.SoftwareRegistry)
			if err != nil {
				return fmt.Errorf("Failed to parse template for driver %q: %w", driverName, err)
			}

			out, err := tpl.Execute(ctx)
			if err != nil {
				return fmt.Errorf("Failed to render template for driver %q: %w", driverName, err)
			}

			softwareRegistry = fmt.Sprintf("%s\n\n%s", softwareRegistry, out)
		}
	}

	// Windows 2003 drivers have a signing issue that prevents auto-install.
	// Instead, the new hardware wizard will request manual driver approval on boot.
	//
	// Some .inf files have one or more SourceDisks sections corresponding to external media.
	// To make the approval and installation a bit less painful, we can set the lookup path to C:\Windows\inf
	// so Windows can find them without prompting the user to attach the CDROM.
	if r.windowsVersion == "2k3" || r.windowsVersion == "xp" {
		tpl, err := pongo2.FromString(`
[Microsoft\Windows\CurrentVersion\Setup]
"SourcePath"=hex(7):{{"C:\\WINDOWS\\inf\\" | toHex}},00,00
`)
		if err != nil {
			return fmt.Errorf("Failed to parse registry template: %w", err)
		}

		softwareRegistry, err = tpl.Execute(pongo2.Context{})
		if err != nil {
			return fmt.Errorf("Failed to render template: %w", err)
		}
	}

	err = r.updateRegistry(r.ctx, dirs["config"], "DRIVERS", driversRegistry)
	if err != nil {
		return err
	}

	err = r.updateRegistry(r.ctx, dirs["config"], "SYSTEM", systemRegistry)
	if err != nil {
		return err
	}

	err = r.updateRegistry(r.ctx, dirs["config"], "SOFTWARE", softwareRegistry)
	if err != nil {
		return err
	}

	return nil
}

// copyDriverFiles copies the files of a driver into the Windows tree using copyFile, returning the source path and installed name of its inf file.
func (r *RepackUtil) copyDriverFiles(windowsRootPath string, dirs map[string]string, driverName string, driverInfo DriverInfo, sourceDir string, skipDebugSymbols bool, copyFile func(src string, dst string) error) (string, string, error) {
	logger := r.logger
	var infSource, infFilename string
	targetBaseDir := filepath.Join(dirs["filerepository"], driverInfo.PackageName)

	// Copy the entire installer to the OEM path.
	oemPath := filepath.Join(windowsRootPath, "Program Files", "Virtio-Win", driverName)
	err := filepath.WalkDir(sourceDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		if d.IsDir() || (skipDebugSymbols && strings.EqualFold(filepath.Ext(path), ".pdb")) {
			return nil
		}

		rel, err := filepath.Rel(sourceDir, path)
		if err != nil {
			return err
		}

		return copyFile(path, filepath.Join(oemPath, rel))
	})
	if err != nil {
		return "", "", err
	}

	// Special cases introduced with viosock.
	// Ideally we should parse the .inf file for DestinationDirs and CopyFiles sections if special cases start adding up.
	for ext, dir := range map[string]string{"svc.exe": dirs["system32"], "lib_x64.dll": dirs["system32"], "lib_x86.dll": dirs["syswow64"]} {
		sourceMatches, err := shared.FindAllMatches(sourceDir, fmt.Sprintf("*%s", ext))
		if err != nil {
			logger.Debugf("failed to find first match %q %q", driverName, ext)
			continue
		}

		for _, sourcePath := range sourceMatches {
			targetName := filepath.Base(sourcePath)
			if strings.HasSuffix(ext, ".dll") {
				idx := strings.LastIndex(targetName, "_")
				if idx < 0 {
					logger.Debugf("Unexpected lib dll for %q: %q", driverName, targetName)
					continue
				}

				targetName = targetName[:idx] + ".dll"
			}

			err = copyFile(sourcePath, filepath.Join(dir, targetName))
			if err != nil {
				return "", "", err
			}
		}
	}

	for ext, dir := range map[string]string{"inf": dirs["inf"], "cat": dirs["drivers"], "dll": dirs["drivers"], "exe": dirs["drivers"], "sys": dirs["drivers"]} {
		sourceMatches, err := shared.FindAllMatches(sourceDir, fmt.Sprintf("*.%s", ext))
		if err != nil {
			logger.Debugf("failed to find first match %q %q", driverName, ext)
			continue
		}

		for _, sourcePath := range sourceMatches {
			targetName := filepath.Base(sourcePath)
			err = copyFile(sourcePath, filepath.Join(targetBaseDir, targetName))
			if err != nil {
				return "", "", err
			}

			if ext == "cat" || ext == "exe" {
				continue
			} else if ext == "inf" {
				targetName = "oem-" + targetName
				infSource = sourcePath
				infFilename = targetName
			}

			// Older versions of Windows don't have a DriverDatabase registry, and will try to re-install all newly detected .inf files, expecting all additional files to be in the same directory.
			if slices.Contains(LegacyWindowsVersions, r.windowsVersion) && ext != "inf" {
				err = copyFile(sourcePath, filepath.Join(dirs["inf"], targetName))
				if err != nil {
					return "", "", err
				}
			}

			err = copyFile(sourcePath, filepath.Join(dir, targetName))
			if err != nil {
				return "", "", err
			}
		}
	}

	return infSource, infFilename, nil
}

func (r *RepackUtil) updateRegistry(ctx context.Context, dir string, hive string, updates string) error {
	if r.windowsVersion == "2k3" || r.windowsVersion == "xp" {
		hive = strings.ToLower(hive)
	}

	_, err := os.Stat(filepath.Join(dir, hive))
	if err != nil && !os.IsNotExist(err) {
		return err
	}

	if err != nil {
		r.logger.WithFields(logrus.Fields{"version": r.windowsVersion, "hive": hive}).Warn("Skipping registry updates for unsupported hive")
		return nil
	}

	r.logger.WithField("hivefile", hive).Debug("Updating Windows registry")
	b := bytes.Buffer{}
	cmdCtx, stdout := r.commandOutput(ctx, &b, &b)
	err = shared.RunCommand(cmdCtx, strings.NewReader(updates), stdout, "hivexregedit", "--merge", fmt.Sprintf("--prefix='HKEY_LOCAL_MACHINE\\%s'", hive), filepath.Join(dir, hive))
	if err != nil {
		return fmt.Errorf("Failed to edit Windows %q registry (%q): %w", hive, b.String(), err)
	}

	return nil
}

func (r *RepackUtil) getWindowsDirectories(rootPath string) (map[string]string, error) {
	dirs := map[string]string{}
	var err error
	dirs["inf"], err = shared.FindFirstMatch(rootPath, "windows", "inf")
	if err != nil {
		return nil, fmt.Errorf("Failed to determine windows/inf path: %w", err)
	}

	dirs["config"], err = shared.FindFirstMatch(rootPath, "windows", "system32", "config")
	if err != nil {
		return nil, fmt.Errorf("Failed to determine windows/system32/config path: %w", err)
	}

	dirs["drivers"], err = shared.FindFirstMatch(rootPath, "windows", "system32", "drivers")
	if err != nil {
		return nil, fmt.Errorf("Failed to determine windows/system32/drivers path: %w", err)
	}

	dirs["filerepository"], err = shared.FindFirstMatch(rootPath, "windows", "system32", "driverstore", "filerepository")
	if err != nil {
		if r.windowsVersion != "2k3" && r.windowsVersion != "xp" {
			return nil, fmt.Errorf("Failed to determine windows/system32/driverstore/filerepository path: %w", err)
		}

		// Windows 2003 doesn't have a file repository.
		dirs["filerepository"] = dirs["inf"]
	}

	dirs["system32"], err = shared.FindFirstMatch(rootPath, "windows", "system32")
	if err != nil {
		return nil, fmt.Errorf("Failed to determine windows/system32 path: %w", err)
	}

	dirs["syswow64"], err = shared.FindFirstMatch(rootPath, "windows", "syswow64")
	if err != nil {
		return nil, fmt.Errorf("Failed to determine windows/syswow64 path: %w", err)
	}

	return dirs, nil
}

func (r *RepackUtil) modifyWimIndex(wimFile string, index int, name string, driverPath string) error {
	wimIndex := strconv.Itoa(index)
	wimPath := filepath.Join(r.cacheDir, "wim", wimIndex)
	wimName := filepath.Base(wimFile)
	logger := r.logger.WithFields(logrus.Fields{"wim": wimName, "idx": wimIndex + ":" + name})
	if !incus.PathExists(wimPath) {
		err := os.MkdirAll(wimPath, 0o755)
		if err != nil {
			return fmt.Errorf("Failed to create directory %q: %w", wimPath, err)
		}
	}

	stagingDir, err := os.MkdirTemp(r.cacheDir, "wim-staging-")
	if err != nil {
		return fmt.Errorf("Failed to create staging directory: %w", err)
	}

	defer func() {
		_ = os.RemoveAll(stagingDir)
	}()

	success := false
	logger.Info("Mounting")
	// Mount wim file
	ctx, stdout := r.commandOutput(r.ctx, nil, nil)
	err = shared.RunCommand(ctx, nil, stdout, "wimlib-imagex", "mountrw", wimFile, wimIndex, wimPath, "--allow-other", "--staging-dir="+stagingDir)
	if err != nil {
		return fmt.Errorf("Failed to mount %q: %w", wimName, err)
	}

	defer func() {
		if !success {
			_ = shared.RunCommand(ctx, nil, stdout, "wimlib-imagex", "unmount", wimPath)
		}
	}()

	logger.Info("Modifying")
	// Create registry entries and copy files, and skip pdb files to keep the WIM small.
	err = r.injectDrivers(wimPath, driverPath, true)
	if err != nil {
		return fmt.Errorf("Failed to inject drivers: %w", err)
	}

	logger.Info("Unmounting")
	err = shared.RunCommand(ctx, nil, stdout, "wimlib-imagex", "unmount", wimPath, "--commit")
	if err != nil {
		return fmt.Errorf("Failed to unmount WIM image %q: %w", wimName, err)
	}

	success = true
	return nil
}
