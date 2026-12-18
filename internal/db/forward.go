package db

import (
	"encoding/json"
	"net/http"
	"sort"
	"sync"
	"sync/atomic"

	"relay-api/internal/util"
)

// normalizeConfigRoute maps a stored route to a known mount ("open"/"free").
func normalizeConfigRoute(route string) string {
	if route == "free" {
		return "free"
	}
	return "open"
}

// configSnapshot is one immutable view of the enabled api_configs, compiled
// and indexed once. Request handlers load the pointer atomically with no lock;
// only an admin write clears it and the next read rebuilds it.
type configSnapshot struct {
	items []APIConfigRow
	index map[string]*configRouteIndex
}

// configLoadMu serialises snapshot builds and invalidation, while the hot
// read path stays lock-free through the atomic pointer above. Serialising
// invalidation matters: a builder must never publish a snapshot that a write
// invalidated while the build was in flight.
var (
	configSnapshotState atomic.Pointer[configSnapshot]
	configLoadMu        sync.Mutex
)

// configRouteIndex is the lookup structure for one mount. It is built once when
// the config cache is loaded, so resolving a request neither walks every config
// nor re-sorts the wildcard patterns.
type configRouteIndex struct {
	exact    map[string]int
	patterns []int // indexes into the cached config slice, most specific first
}

// invalidateAPIConfigCache drops the cached config set; every api_configs write
// calls it so the next read reloads from SQLite.
func invalidateAPIConfigCache() {
	configLoadMu.Lock()
	configSnapshotState.Store(nil)
	configLoadMu.Unlock()
}

// enabledAPIConfigs returns the enabled config set and its per-route index,
// loading both on first use and after any invalidation. The returned slice and
// index are shared and must be treated as read-only.
func enabledAPIConfigs() ([]APIConfigRow, map[string]*configRouteIndex, error) {
	if snapshot := configSnapshotState.Load(); snapshot != nil {
		return snapshot.items, snapshot.index, nil
	}

	configLoadMu.Lock()
	defer configLoadMu.Unlock()
	// Another request may have built it while this one waited for the lock.
	if snapshot := configSnapshotState.Load(); snapshot != nil {
		return snapshot.items, snapshot.index, nil
	}

	items, err := ListEnabledAPIConfigs()
	if err != nil {
		return nil, nil, err
	}
	compileAPIConfigTemplates(items)
	index := buildConfigIndex(items)
	configSnapshotState.Store(&configSnapshot{items: items, index: index})
	return items, index, nil
}

// apiConfigSecretBox decrypts stored api_config keys while the config cache is
// built. It stays nil when the process never wires one (unit tests that only
// exercise the DB package), in which case handlers decrypt per request exactly
// as before.
var apiConfigSecretBox *util.SecretBox

// SetAPIConfigSecretBox installs the process-wide secret box used to decrypt
// cached config keys. Call it once at startup, before serving.
func SetAPIConfigSecretBox(box *util.SecretBox) {
	apiConfigSecretBox = box
}

// compileAPIConfigTemplates parses each config's headers, request/response
// template, upstream URL and stored API key once, when the cache is built, so
// the forwarder does not decode JSON, compile template paths, run url.Parse or
// perform an AES-GCM decryption on every request.
func compileAPIConfigTemplates(items []APIConfigRow) {
	for position := range items {
		config := &items[position]
		if config.Headers != nil && *config.Headers != "" {
			var headers map[string]string
			if err := json.Unmarshal([]byte(*config.Headers), &headers); err == nil && len(headers) > 0 {
				templates := make(map[string]*util.Template, len(headers))
				static := make(map[string]string, len(headers))
				dynamic := false
				for name, value := range headers {
					template := util.ParseTemplate(value)
					templates[name] = template
					if template.Dynamic() {
						dynamic = true
						continue
					}
					static[name] = templateValueString(template.Render(nil))
				}
				config.ParsedHeaders = templates
				config.ParsedHeadersDynamic = dynamic
				if !dynamic {
					// Every header is constant: pre-render once so the relay can
					// copy these directly instead of rendering each request.
					config.ParsedHeadersStatic = static
					staticHTTP := make(http.Header, len(static))
					for name, value := range static {
						staticHTTP[http.CanonicalHeaderKey(name)] = []string{value}
					}
					config.ParsedHeadersStaticHTTP = staticHTTP
				}
			}
		}
		config.ParsedRequestTemplate = compileJSONTemplate(config.RequestTemplate)
		config.ParsedResponseTemplate = compileJSONTemplate(config.ResponseTemplate)
		// The scheme/hostname checks are environment-independent, so caching the
		// parse is safe; the private-host policy (ALLOW_PRIVATE_UPSTREAMS) is
		// applied per request by the handler.
		config.ParsedURL, config.ParsedURLErr = util.ParseUpstreamURL(config.URL)
		if apiConfigSecretBox != nil && config.APIKey != nil && *config.APIKey != "" {
			plaintext, err := apiConfigSecretBox.Decrypt(*config.APIKey)
			if err != nil {
				// Keep the error so the request still fails exactly like the
				// per-request decrypt did, instead of silently serving the
				// config without an Authorization header.
				config.ParsedKeyErr = err
			} else {
				config.ParsedKey = &plaintext
				config.ParsedAuthHeader = []string{"Bearer " + plaintext}
			}
		}
	}
}

// templateValueString renders a constant template value as a header string,
// mirroring routes.asString (JSON-encode non-strings) without importing the
// routes package.
func templateValueString(value any) string {
	switch typed := value.(type) {
	case nil:
		return ""
	case string:
		return typed
	default:
		encoded, err := json.Marshal(typed)
		if err != nil {
			return ""
		}
		return string(encoded)
	}
}

// compileJSONTemplate decodes one stored JSON template value; nil when absent,
// invalid or JSON null (matching the previous parseJSONValue semantics).
func compileJSONTemplate(raw *string) *util.Template {
	if raw == nil || *raw == "" {
		return nil
	}
	var value any
	if err := json.Unmarshal([]byte(*raw), &value); err != nil || value == nil {
		return nil
	}
	return util.ParseTemplate(value)
}

// buildConfigIndex groups configs by mount, indexes exact names and sorts each
// wildcard list from most to least specific.
func buildConfigIndex(items []APIConfigRow) map[string]*configRouteIndex {
	index := map[string]*configRouteIndex{}
	for position := range items {
		route := normalizeConfigRoute(items[position].Route)
		entry := index[route]
		if entry == nil {
			entry = &configRouteIndex{exact: map[string]int{}}
			index[route] = entry
		}
		if util.IsWildcardName(items[position].Name) {
			entry.patterns = append(entry.patterns, position)
			continue
		}
		entry.exact[items[position].Name] = position
	}
	for _, entry := range index {
		sort.SliceStable(entry.patterns, func(a, b int) bool {
			return util.ComparePatternSpecificity(
				items[entry.patterns[a]].Name,
				items[entry.patterns[b]].Name,
			) > 0
		})
	}
	return index
}

// ListEnabledAPIConfigs returns every enabled config, straight from SQLite.
func ListEnabledAPIConfigs() ([]APIConfigRow, error) {
	rows, err := Read().Query(`SELECT ` + apiConfigColumns + ` FROM api_configs WHERE enabled = 1`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var configs []APIConfigRow
	for rows.Next() {
		config, err := scanAPIConfig(rows)
		if err != nil {
			return nil, err
		}
		configs = append(configs, *config)
	}
	return configs, rows.Err()
}

// ResolveAPIConfig maps a request path (below the forwarding mount) to a config:
// exact names first, then wildcard patterns from most to least specific. Only
// configs registered on `route` are considered. The returned rest is the path
// tail the pattern consumed (empty for exact names). The config set comes from
// the in-memory cache, so a warm resolver performs no query at all.
func ResolveAPIConfig(path, route string) (*APIConfigRow, string, error) {
	items, index, err := enabledAPIConfigs()
	if err != nil {
		return nil, "", err
	}
	entry := index[normalizeConfigRoute(route)]
	if entry == nil {
		return nil, "", nil
	}
	if position, ok := entry.exact[path]; ok {
		return &items[position], "", nil
	}
	for _, position := range entry.patterns {
		if rest, ok := util.MatchConfigPattern(items[position].Name, path); ok {
			return &items[position], rest, nil
		}
	}
	return nil, "", nil
}

// FindWildcardConfigBelow explains an unmatched path when a wildcard config is
// one segment short of it (e.g. `/free/stream` vs a `stream/**` config).
func FindWildcardConfigBelow(path, route string) (string, error) {
	if path == "" {
		return "", nil
	}
	items, index, err := enabledAPIConfigs()
	if err != nil {
		return "", err
	}
	entry := index[normalizeConfigRoute(route)]
	if entry == nil {
		return "", nil
	}
	for _, position := range entry.patterns {
		if _, ok := util.MatchConfigPattern(items[position].Name, path+"/x"); ok {
			return items[position].Name, nil
		}
	}
	return "", nil
}
