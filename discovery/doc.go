// Package discovery bundles the FastFarm Discovery OS: a minimal BusyBox
// initramfs (init + scan.sh) that hardware-inventories a bare-metal node and
// posts a core.CheckinRequest to /api/v1/checkin, plus fastfarm-ready.sh,
// the boot-ready callback + 30 s heartbeat agent baked into target OS images.
//
// The shell scripts are POSIX sh (BusyBox ash). This Go file exists so the
// directory is a valid package and so the contract tests in this directory
// (scan_test.go, agents_test.go) can run the scripts against fixture trees
// and verify their JSON unmarshals into the frozen core DTOs.
//
// The container build (Dockerfile.discovery → initrd.img) is intentionally
// not exercised here: it requires Docker and lands with the Wave 3 runtime
// image / CI (WORK_PLAN §5 Stage 3).
package discovery
