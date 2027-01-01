package main

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/svyourmom/fastfarm/internal/api"
	"github.com/svyourmom/fastfarm/internal/builder"
	"github.com/svyourmom/fastfarm/internal/core"
	"github.com/svyourmom/fastfarm/internal/dhcp"
	"github.com/svyourmom/fastfarm/internal/events"
	"github.com/svyourmom/fastfarm/internal/gitsync"
	"github.com/svyourmom/fastfarm/internal/logring"
	"github.com/svyourmom/fastfarm/internal/plugins"
	"github.com/svyourmom/fastfarm/internal/pxe"
	"github.com/svyourmom/fastfarm/internal/store"
	"github.com/svyourmom/fastfarm/internal/unlocker"
	"github.com/svyourmom/fastfarm/web"
)

// shutdownTimeout bounds the graceful drain (in-flight HTTP requests, TFTP
// transfers, git operations) after SIGINT/SIGTERM.
const shutdownTimeout = 10 * time.Second

// logPrefixWriter adapts dnsmasq's arbitrary byte writes to the stdlib
// logger's line-oriented output. Complete lines are prefixed exactly once;
// fragmented writes are reassembled and CRLF is normalized.
type logPrefixWriter struct {
	mu      sync.Mutex
	partial []byte
}

// logf sanitizes complete command log messages, including errors returned by
// subprocesses whose captured output may contain embedded newlines.
func logf(format string, args ...any) {
	log.Printf("%s", sanitizeDHCPLogLine(fmt.Sprintf(format, args...)))
}

// sanitizeDHCPLogLine removes terminal/control characters from dnsmasq output
// before it enters the server log. Newlines are handled by Write as line
// boundaries, so each resulting entry still has the dhcp: prefix.
func sanitizeDHCPLogLine(value string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || r == '\u0085' || r == '\u2028' || r == '\u2029' {
			return -1
		}
		return r
	}, value)
}

func (w *logPrefixWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.partial = append(w.partial, p...)
	for {
		i := bytes.IndexByte(w.partial, '\n')
		if i < 0 {
			break
		}
		line := strings.TrimSuffix(string(w.partial[:i]), "\r")
		w.partial = append([]byte(nil), w.partial[i+1:]...)
		logf("dhcp: %s", sanitizeDHCPLogLine(line))
	}
	return len(p), nil
}

func main() {
	if err := run(); err != nil {
		log.Fatalf("fastfarm: %s", sanitizeDHCPLogLine(err.Error()))
	}
}

func run() error {
	// Server log capture (docs/PLANS/logs-page.md Track A): tee the stdlib
	// logger into a bounded in-memory ring (served by GET /api/v1/logs and
	// tailed by the Logs page) alongside stderr. Tee'd before anything else
	// logs so startup warnings are captured too; docker logs / stderr output
	// is unchanged.
	logRing := logring.New()
	log.SetOutput(io.MultiWriter(os.Stderr, logRing))

	cfg := LoadConfig(nil)
	logRing.SetCapacity(cfg.LogRingLines)
	if !validPort(cfg.HTTPPort) {
		return fmt.Errorf("invalid FF_HTTP_PORT %q", cfg.HTTPPort)
	}
	if err := cfg.ensureDirs(); err != nil {
		return fmt.Errorf("create data dirs: %w", err)
	}

	// Autoexec boot-chain script (Wave 3.5): the chainload stubs staged in
	// the TFTP root loop forever against a DHCP server that always hands
	// them out; iPXE breaks the loop by executing autoexec.ipxe from the
	// TFTP root. Regenerated on every startup so the script always points
	// at the current HTTP port. Failure is non-fatal: TFTP and the health
	// payload still come up, and nodes simply fall back to their normal
	// boot path.
	if err := writeAutoexecScript(cfg.BootloaderDir, cfg.HTTPPort); err != nil {
		logf("fastfarm: warning: write %s: %v", pxe.AutoexecName, err)
	}

	st, err := store.Open(cfg.DBPath)
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	defer func() { _ = st.Close() }()
	bus := events.New()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	pluginsSvc := plugins.New(st)
	if err := pluginsSvc.Start(ctx); err != nil {
		return fmt.Errorf("start plugin service: %w", err)
	}
	defer func() {
		if err := pluginsSvc.Close(); err != nil {
			logf("fastfarm: plugin shutdown: %v", err)
		}
	}()

	// Network auto-detection (FF_BIND_INTERFACE override honored inside).
	// Detection failure is non-fatal: the HTTP/TFTP services still start and
	// the health payload reports what is known.
	det, err := pxe.Detect(cfg.BindInterface)
	if err != nil {
		logf("fastfarm: warning: interface auto-detection failed (%v); continuing degraded", err)
	}

	// Built-in DHCP/DNS/NAT gateway (Head-Node Mode, docs/DHCP_GATEWAY.md):
	// off unless FF_DHCP_ENABLED=true — with the default (disabled) nothing
	// below runs and the appliance behaves exactly as before. When enabled,
	// Start() runs the full guardrail battery (interface required,
	// default-route refusal, subnet-overlap refusal, rogue-DHCP probe,
	// strict bind-interfaces) before touching the host, then assigns the
	// cluster NIC address, raises the dedicated NAT chains, and spawns the
	// managed dnsmasq. A failure here is fatal: the operator explicitly
	// asked for a gateway that cannot be brought up safely, so refusing to
	// start is the fail-closed behavior (decision D5). Close() is deferred
	// so dnsmasq flushes its lease file and the FASTFARM_* chains are torn
	// down on shutdown.
	var dhcpSvc *dhcp.Service
	if cfg.DHCP.Enabled {
		dhcpSvc = dhcp.New(cfg.DHCP.Gateway, dhcp.Deps{Logs: &logPrefixWriter{}})
		if err := dhcpSvc.Start(ctx); err != nil {
			return fmt.Errorf("dhcp gateway: %w", err)
		}
		defer func() {
			if err := dhcpSvc.Close(); err != nil {
				logf("fastfarm: dhcp shutdown: %v", err)
			}
		}()
	}

	// Embedded TFTP serving the staged bootloaders (undionly.kpxe, ipxe.efi).
	// A bind conflict (port 69 taken) is reported through the health payload
	// instead of killing the appliance.
	tftp := pxe.NewServer(pxe.Config{Addr: pxe.DefaultTFTPAddr, Root: cfg.BootloaderDir, EventBus: bus})
	if err := tftp.Listen(); err != nil {
		logf("fastfarm: warning: TFTP not started: %v", err)
	} else {
		go func() {
			if err := tftp.Serve(); err != nil && !errors.Is(err, pxe.ErrServerClosed) {
				logf("fastfarm: tftp: %v", err)
			}
		}()
	}

	// srv is assigned further down (the API options need the health
	// provider, so the wiring is circular); the Counters closure below
	// reads it. The assignment happens before httpSrv.Serve spawns any
	// handler goroutine, and the closure still guards the nil window.
	var srv *api.Server

	// Nil-safe interface for the health payload: with the gateway disabled
	// (the default) DHCP stays nil and the `dhcp` key is omitted from
	// GET /api/v1/pxe/health entirely.
	var dhcpHealth core.DHCPHealthProvider
	if dhcpSvc != nil {
		dhcpHealth = dhcpSvc
	}

	health := pxe.NewHealthProvider(pxe.HealthConfig{
		Interface: det.Interface,
		IPAddress: det.IP,
		TFTP:      tftp,
		DHCP:      dhcpHealth,
		// Live probe (Wave 3.5): report the HTTP service reachable only
		// once the port actually accepts connections, instead of
		// claiming listening unconditionally. A failed dial reports
		// listening plus the dial error so the PXE page shows why.
		HTTP: func() core.ServiceStatus {
			addr := net.JoinHostPort("127.0.0.1", cfg.HTTPPort)
			conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
			if err != nil {
				return core.ServiceStatus{State: core.StateListening, Addr: ":" + cfg.HTTPPort, Error: err.Error()}
			}
			_ = conn.Close()
			return core.ServiceStatus{State: core.StateReachable, Addr: ":" + cfg.HTTPPort}
		},
		Counters: func() core.PXECounters {
			if srv == nil {
				return core.PXECounters{}
			}
			return srv.Counters()
		},
		BootloaderDir:   cfg.BootloaderDir,
		DiscoveryDir:    cfg.DiscoveryDir,
		DefaultImageDir: cfg.DefaultImgDir,
		ImageDir:        cfg.ImageDir,
	})

	// Real image builder (Track 2A): OCI/Containerfile → kernel+initrd
	// extraction → zstd squashfs → atomic swap, with build-state recording
	// and EventBuild publishing.
	//
	// Default starter image (Wave 3A, mixed-arch Track B): the Containerfile
	// + ready agent ship inside the runtime image at /opt/fastfarm/default-
	// image/ (root Dockerfile; source in packaging/default-image/). The
	// dual-arch prebuilt bundles ship at /opt/fastfarm/bundles/ (FF_BUNDLES_
	// DIR); EnsureDefaults seeds default-<arch> from those when present and
	// otherwise falls back to building the host-arch default with buildah on
	// first launch. Running outside the container (dev builds) both are
	// absent, so the source stays unset and EnsureDefaults reports
	// ErrNoDefaultSource — the pre-Wave-3A behavior — and startup continues.
	defaultImageSource := "/opt/fastfarm/default-image/Containerfile"
	if _, err := os.Stat(defaultImageSource); err != nil {
		defaultImageSource = ""
	}
	imgBuilder := builder.New(st,
		builder.WithDataDir(cfg.ImageDir),
		builder.WithDefaultSource(defaultImageSource),
		builder.WithBundlesDir(cfg.BundlesDir),
		builder.WithLogOutputAlways(cfg.LogBuildOutput == LogBuildOutputAlways),
		builder.WithEventBus(bus),
		builder.WithOnBuildComplete(func(img core.Image, status core.BuildStatus) {
			switch status {
			case core.BuildReady:
				pluginsSvc.EmitImageHook(plugins.HookImageReady, img)
			case core.BuildFailed:
				pluginsSvc.EmitImageHook(plugins.HookImageFailed, img)
			}
		}),
	)

	buildQueue := builder.NewQueue(st, imgBuilder,
		builder.WithQueueEventBus(bus),
		builder.WithQueueHostArch(core.HostArch()),
	)
	if err := buildQueue.Start(ctx); err != nil {
		return fmt.Errorf("start image build queue: %w", err)
	}
	defer buildQueue.Close()

	git := gitsync.New(st,
		gitsync.WithEventBus(bus),
		gitsync.WithWorkDir(cfg.GitWorkDir),
		gitsync.WithOnSyncComplete(func(ctx context.Context, synced []core.Image) {
			if srv != nil {
				if err := srv.ResolvePendingPinsForImages(ctx, synced); err != nil {
					logf("api: resolve pending inventory pins after Git sync: %v", err)
				}
				srv.ReconcilePendingBuilds(ctx)
			}
		}),
	)

	unlockerMgr := unlocker.NewManager(cfg.UnlockerDir,
		unlocker.WithBinDir(cfg.UnlockerBinDir),
		unlocker.WithEventBus(bus),
	)
	if err := unlockerMgr.EnsureBaseAssets(); err != nil {
		logf("fastfarm: warning: unlocker base assets: %v", err)
	}

	opts := []api.Option{
		api.WithBuilder(imgBuilder),
		api.WithBuildQueue(buildQueue),
		api.WithHostArch(core.HostArch()),
		api.WithHealth(health),
		api.WithLogRing(logRing),
		api.WithWebFS(web.FS()),
		api.WithImageDir(cfg.ImageDir),
		api.WithSourcesDir(cfg.SourcesDir),
		api.WithDiscoveryDir(cfg.DiscoveryDir),
		api.WithGitSync(git),
		api.WithPlugins(pluginsSvc),
		api.WithUnlocker(unlockerMgr),
	}
	// Decision D4 (docs/PLANS/builtin-dhcp-gateway.md): with the built-in
	// gateway active, node-facing asset URLs (iPXE scripts, checkin replies,
	// FF_SERVER kernel args) point at the cluster NIC IP — nodes boot on
	// the isolated cluster switch and could never reach the management IP.
	// HTTP itself keeps listening on 0.0.0.0:<port>, so the Web UI stays
	// reachable on the management NIC.
	assetIP := det.IP
	if dhcpSvc != nil {
		if ip := dhcpSvc.ClusterIP(); ip != "" {
			assetIP = ip
		}
	}
	if assetIP != "" {
		// Absolute asset URLs in checkin replies and iPXE scripts.
		opts = append(opts, api.WithBaseURL(fmt.Sprintf("http://%s:%s", assetIP, cfg.HTTPPort)))
	}
	srv = api.NewServer(st, bus, opts...)

	// Seed the SSH public key setting from FF_SSH_PUBKEY (the Web UI setting
	// wins once set; docs/DESIGN_SPEC.md §8).
	if cfg.SSHPubkey != "" {
		cur, err := st.GetSetting(ctx, core.SettingSSHPubkey)
		if err != nil {
			logf("fastfarm: warning: read ssh_pubkey setting: %v", err)
		} else if cur == "" {
			if err := st.SetSetting(ctx, core.SettingSSHPubkey, cfg.SSHPubkey); err != nil {
				logf("fastfarm: warning: seed ssh_pubkey setting: %v", err)
			}
		}
	}

	// Default starter image prep (Wave 3A, mixed-arch Track B): on first
	// launch this seeds the per-arch built-in defaults (default-<arch>) from
	// the prebuilt bundles, or builds the host-arch default with buildah
	// (can take a few minutes on a slow network). Wave 3.5: the work runs in
	// the background so it never blocks the HTTP/TFTP services from coming
	// up — nodes can check in and boot while the defaults are still
	// preparing, and the health payload reports them as missing/preparing
	// meanwhile. Failure is non-fatal: it is logged and startup continues.
	// The failure is also recorded on the health provider so the reason
	// shows up in the PXE page's "Recent errors" ring, not just in the logs
	// (docs/PLANS/logs-page.md Track B).
	go func() {
		imgs, err := imgBuilder.EnsureDefaults(ctx)
		if err != nil {
			logf("fastfarm: warning: default images: %v", err)
			health.RecordError(fmt.Sprintf("default-image: %v", err))
			return
		}
		// Snapshot which built-in rows already exist BEFORE registering, so
		// migration copies operator settings only onto rows this launch
		// creates fresh (docs/PLANS/mixed-arch-pxe.md Track B).
		preExisted := make(map[string]bool, len(imgs))
		for _, img := range imgs {
			switch _, err := st.GetImageByID(ctx, img.ID); {
			case err == nil:
				preExisted[img.ID] = true
			case !errors.Is(err, sql.ErrNoRows):
				logf("fastfarm: warning: check existing default image %s: %v", img.ID, err)
			}
		}
		for _, img := range imgs {
			if err := registerDefaultImage(ctx, st, img); err != nil {
				logf("fastfarm: warning: register default image: %v", err)
				health.RecordError(fmt.Sprintf("default-image: %v", err))
				continue
			}
			logf("fastfarm: default image %q ready and registered (arch=%s)", img.Name, img.Arch)
		}
		if err := migrateLegacyDefaultImage(ctx, st, preExisted); err != nil {
			logf("fastfarm: warning: migrate legacy default image: %v", err)
			health.RecordError(fmt.Sprintf("default-image: %v", err))
		}
	}()

	// Git sync poller + reconcile loop.
	if err := git.Start(ctx); err != nil {
		logf("fastfarm: warning: git sync: %v", err)
	}
	defer git.Stop()

	// 90s offline heartbeat sweeper (docs/DESIGN_SPEC.md §3), with companion
	// node.offline hooks dispatched through the bounded plugin worker pool.
	sweeper := api.NewOfflineSweeper(st, bus).WithOnNodeOffline(func(node core.Node) {
		pluginsSvc.EmitNodeHook(plugins.HookNodeOffline, node)
	})
	go sweeper.Run(ctx)

	// HTTP: bind first so the banner only prints once the port is live.
	ln, err := net.Listen("tcp", ":"+cfg.HTTPPort)
	if err != nil {
		return fmt.Errorf("listen :%s: %w", cfg.HTTPPort, err)
	}
	httpSrv := &http.Server{
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	// Graceful drain on SIGINT/SIGTERM.
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		if err := httpSrv.Shutdown(shutdownCtx); err != nil {
			logf("fastfarm: http shutdown: %v", err)
		}
	}()

	if dhcpSvc != nil {
		fmt.Print(renderHeadNodeBanner(det.Interface, det.IP, cfg.HTTPPort, dhcpSvc.Info(), cfg.DHCP.Gateway))
	} else {
		fmt.Print(renderBanner(det.Interface, det.IP, cfg.HTTPPort))
	}

	if err := httpSrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("http serve: %w", err)
	}
	_ = tftp.Close()
	return nil
}

// renderBanner prints the startup banner documented verbatim in
// docs/GETTING_STARTED.md ("What Happens Automatically on Startup"). The
// banner test renders it with the doc's own placeholder values and greps the
// doc, so any drift fails the build.
func renderBanner(iface, ip, port string) string {
	return fmt.Sprintf(`FastFarm ready
Web UI:      http://%s:%s  (no login required)
Interface:   %s (%s)
TFTP:        udp://0.0.0.0:69 (next-server: %s)
Bootfiles:   undionly.kpxe (BIOS) | ipxe.efi (UEFI)
Default OS:  ready
`, ip, port, iface, ip, ip)
}

// renderHeadNodeBanner prints the dual-NIC startup banner documented in
// docs/DHCP_GATEWAY.md ("Startup Banner (Head-Node Mode)"). It is rendered
// only when FF_DHCP_ENABLED=true and the gateway started successfully (a
// failed Start is fatal before this point, so the DHCP line is always
// "active" here). res is the frozen guardrail outcome from Service.Info; gw
// carries the lease time and NAT setting that Resolved does not duplicate.
// The Web UI line shows the management NIC address (operators connect
// there); the cluster lines and next-server show the cluster NIC IP that
// booting nodes actually reach (decision D4).
func renderHeadNodeBanner(mgmtIface, mgmtIP, port string, res *dhcp.Resolved, gw dhcp.Config) string {
	natLine := "disabled (airgapped)"
	if gw.NAT {
		natLine = fmt.Sprintf("active (%s -> %s, MASQUERADE)", res.Interface, res.UpstreamIface)
	}
	prefixLen, _ := res.Subnet.Mask.Size()
	return fmt.Sprintf(`FastFarm ready (Head-Node Mode)
Web UI:       http://%s:%s  (management: %s)
Cluster NIC:  %s (%s/%d)
DHCP:         active (%s–%s, lease %s, Option 93 mixed-arch)
DNS:          forwarding on %s:53
NAT Gateway:  %s
TFTP:         udp://0.0.0.0:69 (next-server: %s)
Bootfiles:    undionly.kpxe (BIOS) | ipxe-x86_64.efi | ipxe-arm64.efi
Default OS:   ready
`, mgmtIP, port, mgmtIface,
		res.Interface, res.GatewayIP, prefixLen,
		res.PoolStart, res.PoolEnd, dhcp.FormatLeaseTime(gw.LeaseTime),
		res.GatewayIP,
		natLine,
		res.GatewayIP)
}

// registerDefaultImage idempotently registers the prepared built-in default
// starter image in SQLite so SelectImage, /assets/default/*, and the Images
// page see it immediately. If a row already exists (restart or operator edit),
// only the build status and artifact paths are refreshed, preserving operator
// settings (priority, tags, enabled, is_default).
func registerDefaultImage(ctx context.Context, st core.Store, img *core.Image) error {
	if img == nil {
		return nil
	}
	existing, err := st.GetImageByID(ctx, img.ID)
	if errors.Is(err, sql.ErrNoRows) {
		existing, err = st.GetImageByName(ctx, img.Name)
	}
	if errors.Is(err, sql.ErrNoRows) {
		_, err = st.CreateImage(ctx, *img)
		return err
	}
	if err != nil {
		return err
	}
	ready := core.BuildReady
	_, err = st.UpdateImageBuild(ctx, existing.ID, core.ImageBuildPatch{
		Status:     &ready,
		KernelPath: &img.KernelPath,
		InitrdPath: &img.InitrdPath,
		RootfsPath: &img.RootfsPath,
	})
	return err
}

// migrateLegacyDefaultImage migrates the pre-mixed-arch built-in "default"
// row onto its per-arch successor (docs/PLANS/mixed-arch-pxe.md Track B):
// when a legacy row with source "builtin" exists and default-<arch> is now
// registered, operator-editable settings (is_default, enabled, priority,
// kernel_args, tags) are copied onto the successor — but only when this
// launch created it fresh (preExisted records the rows that already existed
// before registration, so operator edits on an existing successor win) —
// nodes pinned to or last booted from the legacy row are re-pointed at it,
// and the legacy row is deleted from SQLite. The legacy artifacts on disk
// (<data>/images/default/) are deliberately left in place so a :previous
// rollback stays instant. Rows this function did not produce (operator-
// created images, unsupported or empty legacy arch, successor not yet
// registered) are left untouched.
func migrateLegacyDefaultImage(ctx context.Context, st core.Store, preExisted map[string]bool) error {
	legacy, err := st.GetImageByID(ctx, builder.DefaultImageID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if legacy.Source != core.SourceBuiltin {
		return nil
	}
	arch, ok := core.NormalizeArch(legacy.Arch)
	if !ok {
		logf("fastfarm: warning: legacy default image arch %q is unsupported; leaving the row in place", legacy.Arch)
		return nil
	}
	targetID := builder.DefaultImageIDForArch(arch)
	if _, err := st.GetImageByID(ctx, targetID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			logf("fastfarm: warning: legacy default image not migrated: %s is not registered", targetID)
			return nil
		}
		return err
	}
	if !preExisted[targetID] {
		if _, err := st.UpdateImage(ctx, targetID, core.ImagePatch{
			IsDefault:  &legacy.IsDefault,
			Enabled:    &legacy.Enabled,
			Priority:   &legacy.Priority,
			KernelArgs: &legacy.KernelArgs,
			Tags:       legacy.Tags,
		}); err != nil {
			return fmt.Errorf("store: copy legacy settings to %s: %w", targetID, err)
		}
	}
	// Re-point nodes BEFORE deleting the legacy row: DeleteImage's FK
	// SET NULL would otherwise wipe the pin instead of migrating it.
	nodes, err := st.ListNodes(ctx)
	if err != nil {
		return err
	}
	for _, n := range nodes {
		patch := core.NodePatch{}
		changed := false
		if n.PinnedImageID == builder.DefaultImageID {
			v := targetID
			patch.PinnedImageID = &v
			changed = true
		}
		if n.LastBootedImageID == builder.DefaultImageID {
			v := targetID
			patch.LastBootedID = &v
			changed = true
		}
		if changed {
			if _, err := st.UpdateNode(ctx, n.ID, patch); err != nil {
				return fmt.Errorf("store: re-point node %s: %w", n.ID, err)
			}
		}
	}
	if err := st.DeleteImage(ctx, builder.DefaultImageID); err != nil {
		return fmt.Errorf("store: delete legacy default row: %w", err)
	}
	logf("fastfarm: migrated legacy default image %q to %q", builder.DefaultImageID, targetID)
	return nil
}

// writeAutoexecScript renders the autoexec.ipxe boot-chain script
// (pxe.RenderAutoexec) into dir atomically: a temp file in the same
// directory is written and chmodded, then renamed over the target so a
// concurrent TFTP read never observes a half-written script.
func writeAutoexecScript(dir, httpPort string) error {
	tmp, err := os.CreateTemp(dir, ".autoexec-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	renamed := false
	defer func() {
		if !renamed {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write([]byte(pxe.RenderAutoexec(httpPort))); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o644); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, filepath.Join(dir, pxe.AutoexecName)); err != nil {
		return err
	}
	renamed = true
	return nil
}
