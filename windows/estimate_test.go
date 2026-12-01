package windows

import (
	"bytes"
	"context"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"

	"github.com/lxc/distrobuilder/v3/shared"
)

func writeSizedFiles(t *testing.T, dir string, files map[string]int) {
	t.Helper()

	require.NoError(t, os.MkdirAll(dir, 0o755))
	for name, size := range files {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), bytes.Repeat([]byte{'x'}, size), 0o644))
	}
}

func writeTestDrivers(t *testing.T, driverPath string, version string) {
	t.Helper()

	for driverName := range Drivers {
		require.NoError(t, os.MkdirAll(filepath.Join(driverPath, driverName, version, "amd64"), 0o755))
	}

	writeSizedFiles(t, filepath.Join(driverPath, "vioscsi", version, "amd64"), map[string]int{
		"vioscsi.sys": 1000, "vioscsi.inf": 100, "vioscsi.cat": 10, "vioscsi.pdb": 5000,
	})

	writeSizedFiles(t, filepath.Join(driverPath, "viosock", version, "amd64"), map[string]int{
		"viosocksvc.exe": 200, "viosocklib_x64.dll": 300, "viosocklib_x86.dll": 400, "viosock.sys": 50, "viosock.inf": 20, "viosock.pdb": 999,
	})
}

func TestDriverInjectionSize(t *testing.T) {
	driverPath := t.TempDir()
	writeTestDrivers(t, driverPath, "2k25")
	writeTestDrivers(t, driverPath, "2k8")

	r := NewRepackUtil(t.TempDir(), context.Background(), logrus.New())

	// vioscsi: 1110 installer + 200 inf + 10 cat + 2000 sys.
	// viosock: 970 installer + 900 svc/lib + 40 inf + 1400 dll + 200 exe + 100 sys.
	r.SetWindowsVersionArchitecture("2k25", "amd64")
	size, err := r.driverInjectionSize(driverPath, true)
	require.NoError(t, err)
	require.Equal(t, int64(6930), size)

	// Debug symbols are counted when not skipped.
	size, err = r.driverInjectionSize(driverPath, false)
	require.NoError(t, err)
	require.Equal(t, int64(6930+5000+999), size)

	// Legacy versions copy dll and sys files to the inf directory too.
	r.SetWindowsVersionArchitecture("2k8", "amd64")
	size, err = r.driverInjectionSize(driverPath, true)
	require.NoError(t, err)
	require.Equal(t, int64(6930+1000+700+50), size)
}

func TestCopyDriverFilesMatchesEstimate(t *testing.T) {
	driverPath := t.TempDir()
	writeTestDrivers(t, driverPath, "2k25")

	r := NewRepackUtil(t.TempDir(), context.Background(), logrus.New())
	r.SetWindowsVersionArchitecture("2k25", "amd64")

	root := t.TempDir()
	dirs := map[string]string{}
	for _, name := range []string{"inf", "config", "drivers", "filerepository", "system32", "syswow64"} {
		dirs[name] = filepath.Join(root, name)
	}

	copyFile := func(src string, dst string) error {
		err := os.MkdirAll(filepath.Dir(dst), 0o755)
		if err != nil {
			return err
		}

		return shared.Copy(src, dst)
	}

	for driverName, driverInfo := range Drivers {
		sourceDir := filepath.Join(driverPath, driverName, "2k25", "amd64")
		infSource, infFilename, err := r.copyDriverFiles(root, dirs, driverName, driverInfo, sourceDir, true, copyFile)
		require.NoError(t, err)

		if driverName == "vioscsi" {
			require.Equal(t, filepath.Join(sourceDir, "vioscsi.inf"), infSource)
			require.Equal(t, "oem-vioscsi.inf", infFilename)
		}
	}

	require.FileExists(t, filepath.Join(root, "Program Files", "Virtio-Win", "vioscsi", "vioscsi.sys"))
	require.NoFileExists(t, filepath.Join(root, "Program Files", "Virtio-Win", "vioscsi", "vioscsi.pdb"))
	require.FileExists(t, filepath.Join(dirs["drivers"], "vioscsi.sys"))
	require.FileExists(t, filepath.Join(dirs["inf"], "oem-vioscsi.inf"))
	require.FileExists(t, filepath.Join(dirs["system32"], "viosocklib.dll"))
	require.FileExists(t, filepath.Join(dirs["syswow64"], "viosocklib.dll"))

	var written int64
	require.NoError(t, filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}

		fi, err := d.Info()
		if err != nil {
			return err
		}

		written += fi.Size()
		return nil
	}))

	size, err := r.driverInjectionSize(driverPath, true)
	require.NoError(t, err)

	// The tree holds fewer bytes than were written, since some copies land on the same path.
	require.LessOrEqual(t, written, size)
	require.Equal(t, int64(6930), size)
}

func TestEstimateWimInjectionSize(t *testing.T) {
	_, err := exec.LookPath("wimlib-imagex")
	if err != nil {
		t.Skip("wimlib-imagex not available")
	}

	root := t.TempDir()
	writeSizedFiles(t, filepath.Join(root, "windows", "system32", "config"), map[string]int{
		"DRIVERS": 512, "SYSTEM": 1024, "SOFTWARE": 2048, "SAM": 100,
	})

	wimFile := filepath.Join(t.TempDir(), "test.wim")
	require.NoError(t, exec.Command("wimlib-imagex", "capture", root, wimFile, "one").Run())
	require.NoError(t, exec.Command("wimlib-imagex", "append", root, wimFile, "two").Run())

	driverPath := t.TempDir()
	writeTestDrivers(t, driverPath, "2k25")

	r := NewRepackUtil(t.TempDir(), context.Background(), logrus.New())
	r.SetWindowsVersionArchitecture("2k25", "amd64")

	info, err := r.GetWimInfo(wimFile)
	require.NoError(t, err)
	require.Equal(t, 2, info.ImageCount())

	// Per image: 6930 driver bytes plus 3584 bytes of rewritten hives, plus headroom.
	perImage := int64(6930 + 3584)

	size, err := r.EstimateWimInjectionSize(wimFile, info, driverPath, 0)
	require.NoError(t, err)
	require.Equal(t, 2*(perImage+DefaultHiveHeadroom), size)

	size, err = r.EstimateWimInjectionSize(wimFile, info, driverPath, 4096)
	require.NoError(t, err)
	require.Equal(t, 2*(perImage+4096), size)

	_, err = r.EstimateWimInjectionSize(wimFile, info, driverPath, -1)
	require.Error(t, err)
}

func TestParseWimDirSizes(t *testing.T) {
	out := bytes.NewBufferString(`Full Path           = "/Windows/System32/config"
Uncompressed size = 0 bytes
Full Path           = "/Windows/System32/config/SOFTWARE"
Uncompressed size = 12058624 bytes
`)

	sizes, err := parseWimDirSizes(out)
	require.NoError(t, err)
	require.Equal(t, map[string]int64{"/Windows/System32/config": 0, "/Windows/System32/config/SOFTWARE": 12058624}, sizes)
}
