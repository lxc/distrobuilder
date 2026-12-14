package generators

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/lxc/distrobuilder/v3/shared"
)

func newIncusAgentTest(t *testing.T, dirs ...string) (*incusAgent, string) {
	cacheDir := t.TempDir()
	rootfsDir := filepath.Join(cacheDir, "rootfs")

	for _, dir := range dirs {
		err := os.MkdirAll(filepath.Join(rootfsDir, dir), 0o755)
		require.NoError(t, err)
	}

	generator, err := Load("incus-agent", nil, cacheDir, rootfsDir, shared.DefinitionFile{}, shared.Definition{})
	require.NoError(t, err)
	require.IsType(t, &incusAgent{}, generator)

	return generator.(*incusAgent), rootfsDir
}

func TestIncusAgentGeneratorSystemdCloudInit(t *testing.T) {
	generator, rootfsDir := newIncusAgentTest(t, "lib/systemd/system", "lib/udev/rules.d", "etc/cloud")

	err := os.WriteFile(filepath.Join(rootfsDir, "lib/systemd/libsystemd-shared-252.so"), nil, 0o644)
	require.NoError(t, err)

	err = generator.handleSystemd()
	require.NoError(t, err)

	unit, err := os.ReadFile(filepath.Join(rootfsDir, "lib/systemd/system/incus-agent.service"))
	require.NoError(t, err)
	require.Contains(t, string(unit), "\nExecCondition=/lib/systemd/incus-agent-setup\n")
	require.NotContains(t, string(unit), "ExecStartPre=")

	validateTestFile(t, filepath.Join(rootfsDir, "lib/systemd/system/cloud-init-local.service.d/10-incus-agent.conf"), "[Unit]\nWants=incus-agent.service\nAfter=incus-agent.service\n")
	require.FileExists(t, filepath.Join(rootfsDir, "usr/lib/incus/agent-cloud-init-ordered"))
	require.NoDirExists(t, filepath.Join(rootfsDir, "etc/cloud/cloud.cfg.d"))
}

func TestIncusAgentGeneratorSystemdNoCloudInit(t *testing.T) {
	generator, rootfsDir := newIncusAgentTest(t, "lib/systemd/system", "lib/udev/rules.d")

	err := generator.handleSystemd()
	require.NoError(t, err)

	// Without a known systemd version, keep the setup step that every systemd release understands.
	unit, err := os.ReadFile(filepath.Join(rootfsDir, "lib/systemd/system/incus-agent.service"))
	require.NoError(t, err)
	require.Contains(t, string(unit), "\nExecStartPre=/lib/systemd/incus-agent-setup\n")

	require.NoDirExists(t, filepath.Join(rootfsDir, "lib/systemd/system/cloud-init-local.service.d"))
	require.NoFileExists(t, filepath.Join(rootfsDir, "usr/lib/incus/agent-cloud-init-ordered"))
}

func TestIncusAgentGeneratorOpenRCCloudInit(t *testing.T) {
	generator, rootfsDir := newIncusAgentTest(t, "etc/init.d", "etc/runlevels/boot", "etc/runlevels/default", "usr/local/bin", "etc/cloud")

	err := generator.handleOpenRC()
	require.NoError(t, err)

	// The setup must run in the boot runlevel, ahead of cloud-init, and apply the templates there.
	link, err := os.Readlink(filepath.Join(rootfsDir, "etc/runlevels/boot/incus-agent-setup"))
	require.NoError(t, err)
	require.Equal(t, "/etc/init.d/incus-agent-setup", link)
	require.NoFileExists(t, filepath.Join(rootfsDir, "etc/runlevels/default/incus-agent-setup"))
	require.FileExists(t, filepath.Join(rootfsDir, "etc/runlevels/default/incus-agent"))

	setup, err := os.ReadFile(filepath.Join(rootfsDir, "etc/init.d/incus-agent-setup"))
	require.NoError(t, err)
	require.Contains(t, string(setup), "before cloud-init-ds-identify cloud-init-local hostname")
	require.Contains(t, string(setup), "./incus-agent --apply-templates) || true")

	require.FileExists(t, filepath.Join(rootfsDir, "usr/lib/incus/agent-cloud-init-ordered"))
}
