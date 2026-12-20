package plugins

import (
	"encoding/json"
	"fmt"
	"math"
	"net/url"
	"reflect"
	"regexp"
	"strings"

	"github.com/svyourmom/fastfarm/internal/core"
)

var (
	pluginNameRE    = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)
	capabilityIDRE  = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)
	parameterNameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)
)

// SupportedHookNames is the complete lifecycle-event contract understood by
// the companion plugin dispatcher.
var SupportedHookNames = map[string]bool{
	"node.discovered":  true,
	"node.booting":     true,
	"node.online":      true,
	"node.offline":     true,
	"node.updated":     true,
	"node.deleted":     true,
	"cluster.assigned": true,
	"image.ready":      true,
	"image.failed":     true,
}

// ValidateManifest validates a plugin registration before it is persisted.
// It deliberately does not mutate the request; callers can decide whether to
// normalize empty optional slices.
func ValidateManifest(req core.RegisterPluginRequest) error {
	if len(req.Name) == 0 || len(req.Name) > 64 || !pluginNameRE.MatchString(req.Name) {
		return fmt.Errorf("plugin name must match ^[a-z0-9][a-z0-9-]*$ and be 1-64 characters")
	}
	if strings.TrimSpace(req.Version) == "" {
		return fmt.Errorf("plugin version is required")
	}
	if err := validateCallbackURL(req.CallbackURL); err != nil {
		return err
	}
	if req.Capabilities == nil {
		return fmt.Errorf("capabilities must be a non-nil array")
	}

	capabilityIDs := make(map[string]bool, len(req.Capabilities))
	for i, capability := range req.Capabilities {
		prefix := fmt.Sprintf("capabilities[%d]", i)
		if !capabilityIDRE.MatchString(capability.ID) {
			return fmt.Errorf("%s.id must match ^[a-z0-9][a-z0-9._-]*$", prefix)
		}
		if capabilityIDs[capability.ID] {
			return fmt.Errorf("%s.id %q is duplicated", prefix, capability.ID)
		}
		capabilityIDs[capability.ID] = true
		if strings.TrimSpace(capability.Label) == "" {
			return fmt.Errorf("%s.label is required", prefix)
		}
		if capability.Scope != core.PluginScopeNode && capability.Scope != core.PluginScopeGlobal {
			return fmt.Errorf("%s.scope must be node or global", prefix)
		}

		parameterNames := make(map[string]bool, len(capability.Params))
		for j, param := range capability.Params {
			paramPrefix := fmt.Sprintf("%s.params[%d]", prefix, j)
			if !parameterNameRE.MatchString(param.Name) {
				return fmt.Errorf("%s.name must match ^[a-z0-9][a-z0-9_-]*$", paramPrefix)
			}
			if parameterNames[param.Name] {
				return fmt.Errorf("%s.name %q is duplicated", paramPrefix, param.Name)
			}
			parameterNames[param.Name] = true
			if strings.TrimSpace(param.Label) == "" {
				return fmt.Errorf("%s.label is required", paramPrefix)
			}
			if !validParamType(param.Type) {
				return fmt.Errorf("%s.type is invalid", paramPrefix)
			}
			if param.Type == core.PluginParamSelect && len(param.Options) == 0 {
				return fmt.Errorf("%s.options must not be empty for select parameters", paramPrefix)
			}
			if param.Default != nil {
				if err := validateParamValue(param.Type, param.Default, param.Options); err != nil {
					return fmt.Errorf("%s.default: %w", paramPrefix, err)
				}
			}
		}
	}

	for _, hook := range req.Hooks {
		if !SupportedHookNames[hook] {
			return fmt.Errorf("unsupported lifecycle hook %q", hook)
		}
	}
	return nil
}

// ValidateActionParams validates only parameters declared by the capability.
// Undeclared keys in extra are intentionally passed through unchanged.
func ValidateActionParams(capability core.PluginCapability, extra map[string]any) error {
	for _, param := range capability.Params {
		value, present := extra[param.Name]
		if !present {
			if param.Required {
				return fmt.Errorf("required parameter %q is missing", param.Name)
			}
			continue
		}
		if value == nil {
			return fmt.Errorf("parameter %q must not be null", param.Name)
		}
		if param.Required && isEmptyParamValue(value) {
			return fmt.Errorf("required parameter %q must not be empty", param.Name)
		}
		if err := validateParamValue(param.Type, value, param.Options); err != nil {
			return fmt.Errorf("parameter %q: %w", param.Name, err)
		}
	}
	return nil
}

func validateCallbackURL(raw string) error {
	if raw == "" {
		return fmt.Errorf("callback_url is required")
	}
	if strings.HasSuffix(raw, "/") {
		return fmt.Errorf("callback_url must not have a trailing slash")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("callback_url is invalid: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("callback_url scheme must be http or https")
	}
	if u.Hostname() == "" {
		return fmt.Errorf("callback_url must include a host")
	}
	// url.Parse represents an empty query or fragment with empty RawQuery and
	// Fragment values, so inspect ForceQuery and the original string as well.
	if u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.Contains(raw, "#") {
		return fmt.Errorf("callback_url must not include userinfo, query, or fragment")
	}
	if strings.HasSuffix(u.EscapedPath(), "/") {
		return fmt.Errorf("callback_url must not have a trailing slash")
	}
	return nil
}

func validParamType(t core.PluginParamType) bool {
	switch t {
	case core.PluginParamString, core.PluginParamURL, core.PluginParamNumber,
		core.PluginParamBoolean, core.PluginParamSelect:
		return true
	default:
		return false
	}
}

func isEmptyParamValue(v any) bool {
	if s, ok := v.(string); ok {
		return s == ""
	}
	return false
}

func validateParamValue(t core.PluginParamType, value any, options []string) error {
	switch t {
	case core.PluginParamString:
		if _, ok := value.(string); !ok {
			return fmt.Errorf("must be a string")
		}
	case core.PluginParamURL:
		s, ok := value.(string)
		if !ok {
			return fmt.Errorf("must be a URL string")
		}
		u, err := url.Parse(s)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
			return fmt.Errorf("must be an http or https URL with a host")
		}
	case core.PluginParamNumber:
		if !isJSONNumber(value) {
			return fmt.Errorf("must be a number")
		}
	case core.PluginParamBoolean:
		if _, ok := value.(bool); !ok {
			return fmt.Errorf("must be a boolean")
		}
	case core.PluginParamSelect:
		s, ok := value.(string)
		if !ok {
			return fmt.Errorf("must be a string")
		}
		found := false
		for _, option := range options {
			if option == s {
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("must be one of the declared options")
		}
	default:
		return fmt.Errorf("has an unsupported type")
	}
	return nil
}

// isJSONNumber accepts the numeric representations produced by encoding/json
// as well as ordinary Go numeric values supplied by in-process callers.
func isJSONNumber(v any) bool {
	if n, ok := v.(json.Number); ok {
		f, err := n.Float64()
		return err == nil && !math.IsNaN(f) && !math.IsInf(f, 0)
	}
	rv := reflect.ValueOf(v)
	if !rv.IsValid() {
		return false
	}
	switch rv.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
		reflect.Float32, reflect.Float64:
		f := rv.Convert(reflect.TypeOf(float64(0))).Float()
		return !math.IsNaN(f) && !math.IsInf(f, 0)
	default:
		return false
	}
}
