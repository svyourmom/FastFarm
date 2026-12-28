// Package plugins implements the companion-plugin registry, action proxy,
// and bounded asynchronous lifecycle-hook dispatcher.
package plugins

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/svyourmom/fastfarm/internal/core"
)

const (
	// DefaultTTL is the plugin heartbeat lifetime. Liveness is calculated on
	// every read; there is deliberately no plugin database sweeper.
	DefaultTTL = 90 * time.Second
	// DefaultActionTimeout bounds an operator-triggered plugin request.
	DefaultActionTimeout = 30 * time.Second
	// DefaultHookTimeout bounds each asynchronous lifecycle-hook request.
	DefaultHookTimeout = 5 * time.Second

	// HookWorkerCount and HookQueueSize are the fixed backpressure bounds from
	// docs/PLANS/plugins.md D4.
	HookWorkerCount = 4
	HookQueueSize   = 64

	// maxActionResponseBytes caps proxied companion responses (matching
	// internal/api's 4 MiB request cap) so a misbehaving plugin cannot OOM
	// FastFarm. maxHookDiscardBytes bounds connection-reuse body draining on
	// lifecycle hooks.
	maxActionResponseBytes = 4 << 20
	maxHookDiscardBytes    = 64 << 10
)

// Lifecycle event names supported by the dispatcher.
const (
	HookNodeDiscovered  = "node.discovered"
	HookNodeBooting     = "node.booting"
	HookNodeOnline      = "node.online"
	HookNodeOffline     = "node.offline"
	HookNodeUpdated     = "node.updated"
	HookNodeDeleted     = "node.deleted"
	HookClusterAssigned = "cluster.assigned"
	HookImageReady      = "image.ready"
	HookImageFailed     = "image.failed"
)

// Sentinel errors let the HTTP adapter map failures without parsing strings.
var (
	ErrPluginNotFound     = errors.New("plugin not found")
	ErrPluginOffline      = errors.New("plugin offline")
	ErrCapabilityNotFound = errors.New("capability not found")
	ErrNodeNotFound       = errors.New("node not found")
	ErrBMCRequired        = errors.New("bmc address required")
	ErrBadRequest         = errors.New("bad request")
	ErrActionTimeout      = errors.New("plugin action timeout")
	ErrBadGateway         = errors.New("plugin gateway error")
)

// Option configures a Service.
type Option func(*Service)

// WithNow injects the clock used for registration and computed liveness.
func WithNow(fn func() time.Time) Option {
	return func(s *Service) {
		if fn != nil {
			s.now = fn
		}
	}
}

// WithTTL overrides the heartbeat lifetime (primarily for tests).
func WithTTL(ttl time.Duration) Option { return func(s *Service) { s.ttl = ttl } }

// WithActionClient injects the HTTP client used by the action proxy.
func WithActionClient(client *http.Client) Option {
	return func(s *Service) {
		if client != nil {
			s.actionClient = client
		}
	}
}

// WithHookClient injects the HTTP client used by lifecycle hooks.
func WithHookClient(client *http.Client) Option {
	return func(s *Service) {
		if client != nil {
			s.hookClient = client
		}
	}
}

// WithLogger injects the logger used for asynchronous delivery warnings.
func WithLogger(logger *log.Logger) Option {
	return func(s *Service) {
		if logger != nil {
			s.logger = logger
		}
	}
}

// WithActionTimeout overrides the action deadline. The HTTP client's own
// timeout may make the effective deadline shorter.
func WithActionTimeout(timeout time.Duration) Option {
	return func(s *Service) { s.actionTimeout = timeout }
}

// WithHookTimeout overrides the per-hook deadline.
func WithHookTimeout(timeout time.Duration) Option {
	return func(s *Service) { s.hookTimeout = timeout }
}

// Service owns the plugin registry facade and the bounded hook workers.
type Service struct {
	st core.Store

	now           func() time.Time
	ttl           time.Duration
	actionClient  *http.Client
	hookClient    *http.Client
	actionTimeout time.Duration
	hookTimeout   time.Duration
	logger        *log.Logger

	mu      sync.Mutex
	started bool
	closed  bool
	ctx     context.Context
	cancel  context.CancelFunc
	queue   chan hookJob
	wg      sync.WaitGroup
}

type hookJob struct {
	event string
	node  *core.Node
	// tags is a pre-delete snapshot for node.deleted. Other node hooks leave it
	// nil and resolve the current tags in the worker.
	tags  []string
	image *core.Image
}

// New constructs a plugin service. Start must be called before lifecycle hooks
// are emitted; registry and action methods are usable independently.
func New(st core.Store, opts ...Option) *Service {
	s := &Service{
		st:            st,
		now:           time.Now,
		ttl:           DefaultTTL,
		actionClient:  &http.Client{},
		hookClient:    &http.Client{},
		actionTimeout: DefaultActionTimeout,
		hookTimeout:   DefaultHookTimeout,
		logger:        log.Default(),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s
}

// Start launches four bounded hook workers. It is safe to call Close more
// than once; a stopped service cannot be restarted.
func (s *Service) Start(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return errors.New("plugins: service was closed")
	}
	if s.started {
		return errors.New("plugins: service already started")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	s.ctx, s.cancel = context.WithCancel(ctx)
	s.queue = make(chan hookJob, HookQueueSize)
	s.started = true
	for i := 0; i < HookWorkerCount; i++ {
		s.wg.Add(1)
		go s.worker(s.ctx)
	}
	return nil
}

// Close cancels in-flight hook requests and waits for all workers to exit.
func (s *Service) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	s.started = false
	cancel := s.cancel
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	s.wg.Wait()
	return nil
}

// Register validates and persists a manifest, refreshing its heartbeat.
func (s *Service) Register(ctx context.Context, req core.RegisterPluginRequest) (core.PluginDTO, error) {
	if err := ValidateManifest(req); err != nil {
		return core.PluginDTO{}, fmt.Errorf("%w: %v", ErrBadRequest, err)
	}
	previous, previousErr := s.st.GetPluginByName(ctx, req.Name)
	if previousErr != nil && !errors.Is(previousErr, sql.ErrNoRows) {
		return core.PluginDTO{}, previousErr
	}
	p := core.Plugin{
		Name:          req.Name,
		Version:       req.Version,
		CallbackURL:   req.CallbackURL,
		NeedsBMCCreds: req.NeedsBMCCreds,
		Capabilities:  capabilitiesFromDTO(req.Capabilities),
		Hooks:         append([]string{}, req.Hooks...),
		LastSeenAt:    s.now(),
	}
	stored, err := s.st.UpsertPlugin(ctx, p)
	if err != nil {
		return core.PluginDTO{}, err
	}
	if stored == nil {
		return core.PluginDTO{}, errors.New("plugins: store returned a nil plugin")
	}
	first := errors.Is(previousErr, sql.ErrNoRows)
	manifestChanged := previousErr == nil && (previous == nil ||
		previous.Version != stored.Version ||
		previous.CallbackURL != stored.CallbackURL ||
		len(previous.Capabilities) != len(stored.Capabilities))
	onlineTransition := previousErr == nil && previous != nil && s.Status(*previous) == core.PluginStatusOffline && s.Status(*stored) == core.PluginStatusOnline
	if first || manifestChanged || onlineTransition {
		s.logger.Printf("plugins: registered %s v%s (%d capabilities, %d hooks)", sanitizeLogText(stored.Name), sanitizeLogText(stored.Version), len(stored.Capabilities), len(stored.Hooks))
	}
	return pluginDTO(*stored, s.Status(*stored)), nil
}

// List returns all registered plugins with computed online/offline status.
func (s *Service) List(ctx context.Context) ([]core.PluginDTO, error) {
	plugins, err := s.st.ListPlugins(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]core.PluginDTO, 0, len(plugins))
	for _, p := range plugins {
		out = append(out, pluginDTO(p, s.Status(p)))
	}
	return out, nil
}

// Delete removes a plugin manifest.
func (s *Service) Delete(ctx context.Context, name string) error {
	if err := s.st.DeletePlugin(ctx, name); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: %s", ErrPluginNotFound, name)
		}
		return err
	}
	s.logger.Printf("plugins: deleted %s", sanitizeLogText(name))
	return nil
}

// Status computes liveness from the heartbeat and TTL on every call.
func (s *Service) Status(p core.Plugin) core.PluginStatus {
	if s.now().Sub(p.LastSeenAt) <= s.ttl {
		return core.PluginStatusOnline
	}
	return core.PluginStatusOffline
}

// redactedActionError preserves the original error chain for errors.Is while
// ensuring the API's centralized 5xx logger cannot log a credential again.
type redactedActionError struct {
	cause   error
	message string
}

func (e *redactedActionError) Error() string { return e.message }
func (e *redactedActionError) Unwrap() error { return e.cause }

// ProxyAction validates and forwards one operator-triggered capability. HTTP
// responses from the companion are relayed with their original status and raw
// body; transport failures are returned as 502/504 statuses plus an error.
func (s *Service) ProxyAction(ctx context.Context, pluginName, capabilityID string, req core.PluginActionRequest) (status int, body []byte, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var logPasswords []string
	for _, key := range []string{"bmc_password", "bmc.password"} {
		if value, ok := req.Extra[key].(string); ok {
			logPasswords = append(logPasswords, value)
		}
	}
	defer func() {
		if err != nil {
			original := err.Error()
			message := original
			for _, password := range logPasswords {
				message = redactSecrets(message, password)
			}
			message = redactSecrets(message, "")
			s.logger.Printf("plugins: action %s/%s failed: %s", sanitizeLogText(pluginName), sanitizeLogText(capabilityID), sanitizeLogText(message))
			if message != original {
				err = &redactedActionError{cause: err, message: message}
			}
			return
		}
		s.logger.Printf("plugins: action %s/%s -> HTTP %d", sanitizeLogText(pluginName), sanitizeLogText(capabilityID), status)
	}()
	p, err := s.st.GetPluginByName(ctx, pluginName)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return http.StatusNotFound, nil, fmt.Errorf("%w: %s", ErrPluginNotFound, pluginName)
		}
		return http.StatusInternalServerError, nil, err
	}
	if s.Status(*p) != core.PluginStatusOnline {
		return http.StatusConflict, nil, fmt.Errorf("%w: %s", ErrPluginOffline, pluginName)
	}

	var capability *core.PluginCapability
	for i := range p.Capabilities {
		if p.Capabilities[i].ID == capabilityID {
			capability = &p.Capabilities[i]
			break
		}
	}
	if capability == nil {
		return http.StatusNotFound, nil, fmt.Errorf("%w: %s", ErrCapabilityNotFound, capabilityID)
	}
	extra := req.Extra
	if extra == nil {
		extra = map[string]any{}
	}
	if err := ValidateActionParams(*capability, extra); err != nil {
		return http.StatusBadRequest, nil, fmt.Errorf("%w: %v", ErrBadRequest, err)
	}

	var payload any
	switch capability.Scope {
	case core.PluginScopeNode:
		node, status, err := s.actionNode(ctx, req)
		if err != nil {
			return status, nil, err
		}
		logPasswords = append(logPasswords, node.BMCPassword)
		if p.NeedsBMCCreds && node.BMCIP == "" {
			return http.StatusBadRequest, nil, fmt.Errorf("%w: node %s has no bmc_ip", ErrBMCRequired, node.ID)
		}
		nodeContext, err := s.makeNodeContext(ctx, *node, extra, p.NeedsBMCCreds)
		if err != nil {
			return http.StatusInternalServerError, nil, err
		}
		payload = nodeContext
	case core.PluginScopeGlobal:
		payload = map[string]any{"extra": extra}
	default:
		return http.StatusBadRequest, nil, fmt.Errorf("%w: invalid capability scope", ErrBadRequest)
	}

	return s.postAction(ctx, p.CallbackURL, capability.ID, payload)
}

func (s *Service) actionNode(ctx context.Context, req core.PluginActionRequest) (*core.Node, int, error) {
	var (
		node *core.Node
		err  error
	)
	switch {
	case req.NodeID != "":
		node, err = s.st.GetNodeByID(ctx, req.NodeID)
	case req.MAC != "":
		mac, normalizeErr := normalizePluginMAC(req.MAC)
		if normalizeErr != nil {
			return nil, http.StatusBadRequest, fmt.Errorf("%w: %v", ErrBadRequest, normalizeErr)
		}
		node, err = s.st.GetNodeByMAC(ctx, mac)
	default:
		return nil, http.StatusBadRequest, fmt.Errorf("%w: node_id or mac is required for a node action", ErrBadRequest)
	}
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, http.StatusNotFound, fmt.Errorf("%w: action target", ErrNodeNotFound)
		}
		return nil, http.StatusInternalServerError, err
	}
	return node, 0, nil
}

func (s *Service) postAction(ctx context.Context, callbackURL, capabilityID string, payload any) (int, []byte, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return http.StatusBadRequest, nil, fmt.Errorf("%w: encode action context: %v", ErrBadRequest, err)
	}
	requestCtx, cancel := context.WithTimeout(ctx, s.actionTimeout)
	defer cancel()
	endpoint := strings.TrimRight(callbackURL, "/") + "/actions/" + url.PathEscape(capabilityID)
	req, err := http.NewRequestWithContext(requestCtx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return http.StatusBadGateway, nil, fmt.Errorf("%w: %v", ErrBadGateway, err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.actionClient.Do(req)
	if err != nil {
		return actionHTTPError(err)
	}
	defer resp.Body.Close()
	responseBody, err := io.ReadAll(io.LimitReader(resp.Body, maxActionResponseBytes+1))
	if err != nil {
		return actionHTTPError(err)
	}
	if len(responseBody) > maxActionResponseBytes {
		return http.StatusBadGateway, nil, fmt.Errorf("%w: plugin response exceeded %d bytes", ErrBadGateway, maxActionResponseBytes)
	}
	// Do not interpret or re-marshal the companion response: extra fields and
	// the exact JSON bytes are part of the proxy contract.
	return resp.StatusCode, responseBody, nil
}

func actionHTTPError(err error) (int, []byte, error) {
	if isTimeout(err) {
		return http.StatusGatewayTimeout, nil, fmt.Errorf("%w: %v", ErrActionTimeout, err)
	}
	return http.StatusBadGateway, nil, fmt.Errorf("%w: %v", ErrBadGateway, err)
}

func isTimeout(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

// EmitNodeHook enqueues a node lifecycle event without blocking the caller.
// Events emitted before Start or after Close are ignored; a full queue is
// dropped with a warning rather than applying backpressure to PXE/API paths.
func (s *Service) EmitNodeHook(event string, node core.Node) {
	nodeCopy := node
	s.enqueue(hookJob{event: event, node: &nodeCopy})
}

// EmitNodeHookWithTags enqueues a node lifecycle event with an immutable tag
// snapshot. The node delete handler uses this because DeleteNode cascades the
// tag rows before the asynchronous worker can read them.
func (s *Service) EmitNodeHookWithTags(event string, node core.Node, tags []string) {
	nodeCopy := node
	tagCopy := append([]string{}, tags...)
	s.enqueue(hookJob{event: event, node: &nodeCopy, tags: tagCopy})
}

// EmitImageHook enqueues an image lifecycle event without blocking the caller.
func (s *Service) EmitImageHook(event string, img core.Image) {
	imageCopy := img
	s.enqueue(hookJob{event: event, image: &imageCopy})
}

func (s *Service) enqueue(job hookJob) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.started || s.closed || s.queue == nil {
		return
	}
	select {
	case s.queue <- job:
	default:
		s.logger.Printf("plugins: dropping %s hook: queue full", sanitizeLogText(job.event))
	}
}

func (s *Service) worker(ctx context.Context) {
	defer s.wg.Done()
	for {
		select {
		case <-ctx.Done():
			return
		case job := <-s.queue:
			s.deliverHook(ctx, job)
		}
	}
}

func (s *Service) deliverHook(ctx context.Context, job hookJob) {
	if s.st == nil {
		return
	}
	plugins, err := s.st.ListPlugins(ctx)
	if err != nil {
		s.logger.Printf("plugins: list subscribers for %s: %s", sanitizeLogText(job.event), sanitizeLogText(err.Error()))
		return
	}
	for i := range plugins {
		p := &plugins[i]
		if !subscribes(p.Hooks, job.event) || s.Status(*p) != core.PluginStatusOnline {
			continue
		}
		var payload any
		if job.node != nil {
			context, err := s.makeNodeContext(ctx, *job.node, map[string]any{}, p.NeedsBMCCreds)
			if err != nil {
				s.logHookError(job.event, p.Name, err, job.node.BMCPassword)
				continue
			}
			if job.tags != nil {
				context.Tags = append([]string{}, job.tags...)
			}
			payload = context
		} else if job.image != nil {
			payload = core.PluginImageContext{
				ImageID: job.image.ID,
				Name:    job.image.Name,
				Arch:    job.image.Arch,
				Extra:   map[string]any{},
			}
		} else {
			continue
		}
		if err := s.postHook(ctx, p.CallbackURL, job.event, payload); err != nil {
			password := ""
			if job.node != nil {
				password = job.node.BMCPassword
			}
			s.logHookError(job.event, p.Name, err, password)
		}
	}
}

func subscribes(hooks []string, event string) bool {
	for _, hook := range hooks {
		if hook == event {
			return true
		}
	}
	return false
}

func (s *Service) postHook(ctx context.Context, callbackURL, event string, payload any) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("encode hook context: %w", err)
	}
	requestCtx, cancel := context.WithTimeout(ctx, s.hookTimeout)
	defer cancel()
	endpoint := strings.TrimRight(callbackURL, "/") + "/hooks/" + url.PathEscape(event)
	req, err := http.NewRequestWithContext(requestCtx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.hookClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxHookDiscardBytes))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// Do not include the response body: companion errors are untrusted and
		// may echo credentials.
		return fmt.Errorf("plugin returned HTTP %d", resp.StatusCode)
	}
	return nil
}

func (s *Service) logHookError(event, plugin string, err error, password string) {
	message := redactSecrets(err.Error(), password)
	s.logger.Printf("plugins: hook %s delivery to %s failed: %s", sanitizeLogText(event), sanitizeLogText(plugin), sanitizeLogText(message))
}

var pluginSecretKeyPattern = regexp.MustCompile(`(?i)(bmc[._-]?password["']?\s*[:=]\s*)(?:"(?:\\.|[^"\\])*"|'(?:\\.|[^'\\])*'|[^\s;,}]+)`)

// sanitizeLogText prevents plugin metadata and companion errors from creating
// additional server-log lines. Stored plugin data and returned errors remain
// unchanged; only the logging boundary is sanitized.
func sanitizeLogText(value string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || r == '\u0085' || r == '\u2028' || r == '\u2029' {
			return -1
		}
		return r
	}, value)
}

func redactSecrets(message, password string) string {
	// Replace the known credential first so a quoted value containing spaces
	// cannot be partially redacted by the structured-key pass below.
	if password != "" {
		message = strings.ReplaceAll(message, password, "[redacted]")
	}
	message = pluginSecretKeyPattern.ReplaceAllString(message, "${1}[redacted]")
	message = strings.ReplaceAll(message, "bmc.password", "[redacted]")
	return message
}

// makeNodeContext loads the authoritative related records and attaches BMC
// credentials only when the destination plugin explicitly requested them.
func (s *Service) makeNodeContext(ctx context.Context, node core.Node, extra map[string]any, attachBMC bool) (core.PluginNodeContext, error) {
	if extra == nil {
		extra = map[string]any{}
	}
	tags, err := s.st.ListNodeTags(ctx, node.ID)
	if err != nil {
		return core.PluginNodeContext{}, err
	}
	tagNames := make([]string, 0, len(tags))
	for _, tag := range tags {
		tagNames = append(tagNames, tag.Tag)
	}
	lastBooted, err := s.imageName(ctx, node.LastBootedImageID)
	if err != nil {
		return core.PluginNodeContext{}, err
	}
	pinned, err := s.imageName(ctx, node.PinnedImageID)
	if err != nil {
		return core.PluginNodeContext{}, err
	}
	context := core.PluginNodeContext{
		NodeID:          node.ID,
		MAC:             node.MAC,
		Hostname:        node.Hostname,
		IP:              node.IPAddress,
		Arch:            node.Arch,
		Status:          node.Status,
		LastBootedImage: lastBooted,
		PinnedImage:     pinned,
		Tags:            tagNames,
		ClusterID:       node.ClusterID,
		ClusterRole:     node.ClusterRole,
		Extra:           extra,
	}
	if attachBMC && node.BMCIP != "" {
		context.BMC = &core.PluginBMCContext{
			IP:       node.BMCIP,
			Username: node.BMCUser,
			Password: node.BMCPassword,
		}
	}
	return context, nil
}

func (s *Service) imageName(ctx context.Context, id string) (string, error) {
	if id == "" {
		return "", nil
	}
	img, err := s.st.GetImageByID(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return img.Name, nil
}

func capabilitiesFromDTO(in []core.PluginCapabilityDTO) []core.PluginCapability {
	out := make([]core.PluginCapability, 0, len(in))
	for _, capability := range in {
		params := make([]core.PluginParam, 0, len(capability.Params))
		for _, param := range capability.Params {
			params = append(params, core.PluginParam{
				Name: param.Name, Label: param.Label, Type: param.Type,
				Required: param.Required, Default: param.Default,
				Placeholder: param.Placeholder, Options: append([]string{}, param.Options...),
			})
		}
		out = append(out, core.PluginCapability{
			ID: capability.ID, Label: capability.Label, Scope: capability.Scope,
			Confirm: capability.Confirm, Danger: capability.Danger,
			RequiresTags: append([]string{}, capability.RequiresTags...), Params: params,
		})
	}
	return out
}

func pluginDTO(p core.Plugin, status core.PluginStatus) core.PluginDTO {
	capabilities := make([]core.PluginCapabilityDTO, 0, len(p.Capabilities))
	for _, capability := range p.Capabilities {
		params := make([]core.PluginParamDTO, 0, len(capability.Params))
		for _, param := range capability.Params {
			params = append(params, core.PluginParamDTO{
				Name: param.Name, Label: param.Label, Type: param.Type,
				Required: param.Required, Default: param.Default,
				Placeholder: param.Placeholder, Options: append([]string{}, param.Options...),
			})
		}
		capabilities = append(capabilities, core.PluginCapabilityDTO{
			ID: capability.ID, Label: capability.Label, Scope: capability.Scope,
			Confirm: capability.Confirm, Danger: capability.Danger,
			RequiresTags: append([]string{}, capability.RequiresTags...), Params: params,
		})
	}
	return core.PluginDTO{
		Name: p.Name, Version: p.Version, CallbackURL: p.CallbackURL,
		NeedsBMCCreds: p.NeedsBMCCreds, Status: status,
		Capabilities: capabilities, Hooks: append([]string{}, p.Hooks...),
		LastSeenAt: p.LastSeenAt,
	}
}

// normalizePluginMAC mirrors the store's accepted MAC notation so action
// requests work consistently with both the SQLite adapter and test fakes.
func normalizePluginMAC(mac string) (string, error) {
	var digits strings.Builder
	for _, r := range strings.TrimSpace(mac) {
		switch {
		case r >= '0' && r <= '9':
			digits.WriteRune(r)
		case r >= 'a' && r <= 'f':
			digits.WriteRune(r)
		case r >= 'A' && r <= 'F':
			digits.WriteRune(r + ('a' - 'A'))
		case r == ':' || r == '-' || r == '.' || r == ' ':
		default:
			return "", fmt.Errorf("invalid MAC address %q", mac)
		}
	}
	hexDigits := digits.String()
	if len(hexDigits) != 12 {
		return "", fmt.Errorf("invalid MAC address %q", mac)
	}
	parts := make([]string, 6)
	for i := range parts {
		parts[i] = hexDigits[2*i : 2*i+2]
	}
	return strings.Join(parts, ":"), nil
}
