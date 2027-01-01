package generators

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	incus "github.com/lxc/incus/v7/shared/util"

	"github.com/lxc/distrobuilder/v3/image"
	"github.com/lxc/distrobuilder/v3/shared"
)

var incusAgentSetupScript = `#!/bin/sh
set -eu
PREFIX="/run/incus_agent"
CDROM="/dev/disk/by-id/scsi-0QEMU_QEMU_CD-ROM_incus_agent"

# Functions.
mount_virtiofs() {
    mount -t virtiofs config "${PREFIX}.mnt" >/dev/null 2>&1
}

mount_9p() {
    modprobe 9pnet_virtio >/dev/null 2>&1 || true
    mount -t 9p config "${PREFIX}.mnt" -o access=0,trans=virtio,size=1048576 >/dev/null 2>&1
}

mount_cdrom() {
    mount "${CDROM}" "${PREFIX}.mnt" >/dev/null 2>&1
}

fail() {
    # Check if we already have an agent in place.
    # This will typically be true during restart in the case of a cdrom-based setup.
    if [ -x "${PREFIX}/incus-agent" ]; then
        echo "${1}, reusing existing agent"
        exit 0
    fi

    # Cleanup and fail.
    umount -l "${PREFIX}" >/dev/null 2>&1 || true
    eject "${CDROM}" >/dev/null 2>&1 || true
    rmdir "${PREFIX}" >/dev/null 2>&1 || true
    echo "${1}, failing"

    exit 1
}

# Try getting an agent drive.
mkdir -p "${PREFIX}.mnt"
mount_9p || mount_virtiofs || mount_cdrom || fail "Couldn't mount 9p or cdrom"

# Setup the mount target.
umount -l "${PREFIX}" >/dev/null 2>&1 || true
mkdir -p "${PREFIX}"
mount -t tmpfs tmpfs "${PREFIX}" -o mode=0700,size=50M

# Copy the data.
cp -Ra "${PREFIX}.mnt/"* "${PREFIX}"

# Unmount the temporary mount.
umount "${PREFIX}.mnt"
rmdir "${PREFIX}.mnt"

# Eject the cdrom in case it's present.
eject "${CDROM}" >/dev/null 2>&1 || true

# Fix up permissions.
chown -R root:root "${PREFIX}"

# Attempt to restore SELinux labels.
restorecon -R "${PREFIX}" >/dev/null 2>&1 || true

exit 0
`

type incusAgent struct {
	common
}

// RunLXC is not supported.
func (g *incusAgent) RunLXC(img *image.LXCImage, target shared.DefinitionTargetLXC) error {
	return ErrNotSupported
}

// RunIncus creates systemd unit files for the agent.
func (g *incusAgent) RunIncus(img *image.IncusImage, target shared.DefinitionTargetIncus) error {
	initFile := filepath.Join(g.sourceDir, "sbin", "init")

	fi, err := os.Lstat(initFile)
	if err != nil {
		return fmt.Errorf("Failed to stat file %q: %w", initFile, err)
	}

	if fi.Mode()&os.ModeSymlink != 0 {
		linkTarget, err := os.Readlink(initFile)
		if err != nil {
			return fmt.Errorf("Failed to read link %q: %w", initFile, err)
		}

		if strings.Contains(linkTarget, "systemd") {
			return g.handleSystemd()
		}

		if strings.Contains(linkTarget, "busybox") {
			return g.getInitSystemFromInittab()
		}

		return nil
	}

	// openwrt is the only distro using procd
	_, err = os.Stat(filepath.Join(g.sourceDir, "etc", "openwrt_version"))
	if err == nil {
		return g.handleProcd()
	}

	return g.getInitSystemFromInittab()
}

// Run does nothing.
func (g *incusAgent) Run() error {
	return nil
}

func (g *incusAgent) handleSystemd() error {
	systemdPath := filepath.Join("/", "lib", "systemd")
	if !incus.PathExists(filepath.Join(g.sourceDir, systemdPath)) {
		systemdPath = filepath.Join("/", "usr", "lib", "systemd")
	}

	// A failed setup on a non-Incus host then skips the unit rather than failing it, ExecCondition= needs systemd 243.
	setupDirective := "ExecStartPre"
	if g.systemdVersion() >= 243 {
		setupDirective = "ExecCondition"
	}

	incusAgentServiceUnit := fmt.Sprintf(`[Unit]
Description=Incus - agent
Documentation=https://linuxcontainers.org/incus/docs/main/
Before=multi-user.target cloud-init.target cloud-init.service cloud-init-local.service
DefaultDependencies=no

[Service]
Type=notify
WorkingDirectory=-/run/incus_agent
%s=%s/incus-agent-setup
ExecStart=/run/incus_agent/incus-agent
Restart=on-failure
RestartSec=5s
StartLimitInterval=60
StartLimitBurst=10
`, setupDirective, systemdPath)

	path := filepath.Join(g.sourceDir, systemdPath, "system", "incus-agent.service")

	err := os.WriteFile(path, []byte(incusAgentServiceUnit), 0o644)
	if err != nil {
		return fmt.Errorf("Failed to write file %q: %w", path, err)
	}

	path = filepath.Join(g.sourceDir, systemdPath, "incus-agent-setup")

	err = os.WriteFile(path, []byte(incusAgentSetupScript), 0o755)
	if err != nil {
		return fmt.Errorf("Failed to write file %q: %w", path, err)
	}

	udevPath := filepath.Join("/", "lib", "udev", "rules.d")
	stat, err := os.Lstat(filepath.Join(g.sourceDir, "lib", "udev"))
	if err == nil && stat.Mode()&os.ModeSymlink != 0 || !incus.PathExists(filepath.Dir(filepath.Join(g.sourceDir, udevPath))) {
		udevPath = filepath.Join("/", "usr", "lib", "udev", "rules.d")
	}

	incusAgentRules := `SYMLINK=="virtio-ports/org.linuxcontainers.incus", TAG+="systemd", ENV{SYSTEMD_WANTS}+="incus-agent.service"
`
	err = os.WriteFile(filepath.Join(g.sourceDir, udevPath, "99-incus-agent.rules"), []byte(incusAgentRules), 0o400)
	if err != nil {
		return fmt.Errorf("Failed to write file %q: %w", filepath.Join(g.sourceDir, udevPath, "99-incus-agent.rules"), err)
	}

	return g.handleCloudInit(systemdPath)
}

// handleCloudInit lets cloud-init consume the seed written by the agent on the same boot.
func (g *incusAgent) handleCloudInit(systemdPath string) error {
	if !incus.PathExists(filepath.Join(g.sourceDir, "etc", "cloud")) {
		return nil
	}

	// Pull the agent in ahead of cloud-init's local stage, udev only starts it once the virtio port shows up.
	dropInDir := filepath.Join(g.sourceDir, systemdPath, "system", "cloud-init-local.service.d")

	err := os.MkdirAll(dropInDir, 0o755)
	if err != nil {
		return fmt.Errorf("Failed to create directory %q: %w", dropInDir, err)
	}

	dropIn := `[Unit]
Wants=incus-agent.service
After=incus-agent.service
`

	path := filepath.Join(dropInDir, "10-incus-agent.conf")

	err = os.WriteFile(path, []byte(dropIn), 0o644)
	if err != nil {
		return fmt.Errorf("Failed to write file %q: %w", path, err)
	}

	return g.writeCloudInitOrderedMarker()
}

// writeCloudInitOrderedMarker tells the agent that it runs ahead of cloud-init's local stage, so no reboot is needed.
func (g *incusAgent) writeCloudInitOrderedMarker() error {
	if !incus.PathExists(filepath.Join(g.sourceDir, "etc", "cloud")) {
		return nil
	}

	markerDir := filepath.Join(g.sourceDir, "usr", "lib", "incus")

	err := os.MkdirAll(markerDir, 0o755)
	if err != nil {
		return fmt.Errorf("Failed to create directory %q: %w", markerDir, err)
	}

	path := filepath.Join(markerDir, "agent-cloud-init-ordered")

	err = os.WriteFile(path, nil, 0o644)
	if err != nil {
		return fmt.Errorf("Failed to write file %q: %w", path, err)
	}

	return nil
}

// systemdVersion returns the major version of systemd in the rootfs, or 0 if it can't be found.
func (g *incusAgent) systemdVersion() int {
	for _, dir := range []string{"lib/systemd", "usr/lib/systemd", "usr/lib64/systemd", "usr/lib/*/systemd"} {
		matches, _ := filepath.Glob(filepath.Join(g.sourceDir, dir, "libsystemd-shared-*.so"))
		for _, match := range matches {
			version := strings.TrimPrefix(filepath.Base(match), "libsystemd-shared-")
			version, _, _ = strings.Cut(version, ".")
			version, _, _ = strings.Cut(version, "-")

			major, err := strconv.Atoi(version)
			if err == nil {
				return major
			}
		}
	}

	return 0
}

func (g *incusAgent) handleOpenRC() error {
	incusAgentScript := `#!/sbin/openrc-run

description="Incus - agent"
command=/run/incus_agent/incus-agent
command_background=true
pidfile=/run/incus-agent.pid
start_stop_daemon_args="--chdir /run/incus_agent"
required_dirs=/run/incus_agent

depend() {
	need incus-agent-setup
	after incus-agent-setup
	before cloud-init
	before cloud-init-local
}
`

	err := os.WriteFile(filepath.Join(g.sourceDir, "/etc/init.d/incus-agent"), []byte(incusAgentScript), 0o755)
	if err != nil {
		return fmt.Errorf("Failed to write file %q: %w", filepath.Join(g.sourceDir, "/etc/init.d/incus-agent"), err)
	}

	err = os.Symlink("/etc/init.d/incus-agent", filepath.Join(g.sourceDir, "/etc/runlevels/default/incus-agent"))
	if err != nil {
		return fmt.Errorf("Failed to create symlink %q: %w", filepath.Join(g.sourceDir, "/etc/runlevels/default/incus-agent"), err)
	}

	// Runs in the boot runlevel so templates, including the cloud-init seed, land before cloud-init starts.
	incusConfigShareMountScript := `#!/sbin/openrc-run

description="Incus - agent - setup"

depend() {
	need localmount
	after localmount modules
	before cloud-init-ds-identify cloud-init-local hostname
}

start() {
	ebegin "Setting up the Incus agent"
	/usr/local/bin/incus-agent-setup || { eend 1; return 1; }

	# Agents without --apply-templates seed later from the default runlevel instead.
	(cd /run/incus_agent && ./incus-agent --apply-templates) || true
	eend 0
}
`

	err = os.WriteFile(filepath.Join(g.sourceDir, "/etc/init.d/incus-agent-setup"), []byte(incusConfigShareMountScript), 0o755)
	if err != nil {
		return fmt.Errorf("Failed to write file %q: %w", filepath.Join(g.sourceDir, "/etc/init.d/incus-agent-setup"), err)
	}

	err = os.Symlink("/etc/init.d/incus-agent-setup", filepath.Join(g.sourceDir, "/etc/runlevels/boot/incus-agent-setup"))
	if err != nil {
		return fmt.Errorf("Failed to create symlink %q: %w", filepath.Join(g.sourceDir, "/etc/runlevels/boot/incus-agent-setup"), err)
	}

	path := filepath.Join(g.sourceDir, "/usr/local/bin", "incus-agent-setup")

	err = os.WriteFile(path, []byte(incusAgentSetupScript), 0o755)
	if err != nil {
		return fmt.Errorf("Failed to write file %q: %w", path, err)
	}

	return g.writeCloudInitOrderedMarker()
}

func (g *incusAgent) handleProcd() error {
	incusAgentProcdScript := `#!/etc/rc.common
START=05
STOP=85
USE_PROCD=1

start_service() {
	# set up the /run/incus_agent directory
	if [ ! -x /usr/local/sbin/incus-agent-setup ]; then
		echo "incus-agent-setup script not found"
		return 1
	fi

	/usr/local/sbin/incus-agent-setup || return $?

	procd_open_instance
	# procd can't change directory, so we need a wrapper script
	procd_set_param command /usr/local/sbin/incus-agent-wrapper
	# wait 5 seconds before restarting;
	# if it fails more than 10 times in 5 minutes, consider it crashed
	procd_set_param respawn 300 5 10
	procd_set_param stdout 1
	procd_set_param stderr 1
}

service_stopped() {
	umount -l /run/incus_agent
	rmdir /run/incus_agent
}
`

	incusAgentWrapperScript := `#!/bin/sh
if [ ! -d /run/incus_agent ]; then
	echo "incus-agent runtime directory /run/incus_agent not present!"
	exit 1
fi

cd /run/incus_agent

exec /run/incus_agent/incus-agent $@
`

	initPath := filepath.Join(g.sourceDir, "/etc/init.d/incus-agent")

	err := os.WriteFile(initPath, []byte(incusAgentProcdScript), 0o755)
	if err != nil {
		return fmt.Errorf("Failed to write file %q: %w", initPath, err)
	}

	initPathStart := filepath.Join(g.sourceDir, "/etc/rc.d/S05incus-agent")
	err = os.Symlink("/etc/init.d/incus-agent", initPathStart)
	if err != nil {
		return fmt.Errorf("Failed to create symlink %q: %w", initPathStart, err)
	}

	initPathKill := filepath.Join(g.sourceDir, "/etc/rc.d/K85incus-agent")
	err = os.Symlink("/etc/init.d/incus-agent", initPathKill)
	if err != nil {
		return fmt.Errorf("Failed to create symlink %q: %w", initPathKill, err)
	}

	// not present by default on openwrt
	sbinPath := filepath.Join(g.sourceDir, "/usr/local/sbin")

	err = os.MkdirAll(sbinPath, 0o755)
	if err != nil {
		return fmt.Errorf("Failed to create directory %q: %w", sbinPath, err)
	}

	wrapperPath := filepath.Join(g.sourceDir, "/usr/local/sbin", "incus-agent-wrapper")

	err = os.WriteFile(wrapperPath, []byte(incusAgentWrapperScript), 0o755)
	if err != nil {
		return fmt.Errorf("Failed to write file %q: %w", wrapperPath, err)
	}

	setupPath := filepath.Join(g.sourceDir, "/usr/local/sbin", "incus-agent-setup")

	err = os.WriteFile(setupPath, []byte(incusAgentSetupScript), 0o755)
	if err != nil {
		return fmt.Errorf("Failed to write file %q: %w", setupPath, err)
	}

	return nil
}

func (g *incusAgent) getInitSystemFromInittab() error {
	f, err := os.Open(filepath.Join(g.sourceDir, "etc", "inittab"))
	if err != nil {
		return fmt.Errorf("Failed to open file %q: %w", filepath.Join(g.sourceDir, "etc", "inittab"), err)
	}

	defer f.Close()

	scanner := bufio.NewScanner(f)

	for scanner.Scan() {
		if strings.Contains(scanner.Text(), "sysinit") && strings.Contains(scanner.Text(), "openrc") {
			return g.handleOpenRC()
		}
	}

	return errors.New("Failed to determine init system")
}
