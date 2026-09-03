package v1

import (
	"encoding/json"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	yaml "gopkg.in/yaml.v2"
)

// ACM synthetic metric support.
//
// The ACM Grafana dashboards drive their "Label" template variable from a
// synthetic metric named "acm_label_names" that does not exist in Thanos. In the
// legacy path this metric is served by rbac-query-proxy from the managed-cluster
// label allowlist ConfigMap (proxy/pkg/proxy/proxy.go:handleManagedClusterLabelQuery).
//
// To let Grafana talk to observatorium-api directly (bypassing rbac-query-proxy),
// this middleware serves the same synthetic responses from the same allowlist
// ConfigMap. It is user-agnostic: the response is the set of managed-cluster
// label KEYS, which carry no per-cluster data, so it short-circuits before the
// authorization middleware (authn still applies via the global middleware chain).

const (
	acmLabelNamesMetric      = "acm_label_names"
	acmLabelNameLabel        = "label_name"
	defaultAllowlistFilePath = "/etc/managed-cluster-label-allowlist/managed_cluster.yaml"
	allowlistFileEnvVar      = "ACM_LABEL_ALLOWLIST_FILE"
	allowlistReloadTTL       = 30 * time.Second
)

// syntheticPromLabelRegex mirrors informer.promLabelRegex in rbac-query-proxy so
// the sanitized label names are byte-identical to the legacy path.
var syntheticPromLabelRegex = regexp.MustCompile(`[^\w]+`)

// managedClusterLabelList is the on-disk shape of the allowlist ConfigMap value.
// Mirrors informer.ManagedClusterLabelList.
type managedClusterLabelList struct {
	IgnoreList []string `yaml:"ignore_labels,omitempty"`
	LabelList  []string `yaml:"labels"`
}

// allowlistProvider reads the allowlist ConfigMap file and caches the sanitized
// label names with a short TTL so ConfigMap updates are picked up without a restart.
type allowlistProvider struct {
	path string

	mtx      sync.RWMutex
	cached   []string
	loadedAt time.Time
	ttl      time.Duration
}

func newAllowlistProvider(path string) *allowlistProvider {
	return &allowlistProvider{path: path, ttl: allowlistReloadTTL}
}

// labels returns the sanitized managed-cluster label names, in ConfigMap order.
func (p *allowlistProvider) labels() []string {
	p.mtx.RLock()
	if p.cached != nil && time.Since(p.loadedAt) < p.ttl {
		defer p.mtx.RUnlock()
		return p.cached
	}
	p.mtx.RUnlock()

	p.mtx.Lock()
	defer p.mtx.Unlock()
	// Re-check after acquiring the write lock.
	if p.cached != nil && time.Since(p.loadedAt) < p.ttl {
		return p.cached
	}

	labels := loadSanitizedLabels(p.path)
	// On read error keep serving the last good cache (labels==nil), else refresh.
	if labels != nil {
		p.cached = labels
		p.loadedAt = time.Now()
	}
	return p.cached
}

// loadSanitizedLabels reads and sanitizes the allowlist file. Returns nil on error.
func loadSanitizedLabels(path string) []string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	list := &managedClusterLabelList{}
	if err := yaml.Unmarshal(raw, list); err != nil {
		return nil
	}
	out := make([]string, 0, len(list.LabelList))
	for _, l := range list.LabelList {
		out = append(out, syntheticPromLabelRegex.ReplaceAllString(l, "_"))
	}
	return out
}

// WithSyntheticManagedClusterLabels returns a read middleware that intercepts
// requests for the synthetic acm_label_names metric and serves them from the
// managed-cluster label allowlist ConfigMap. All other requests pass through.
func WithSyntheticManagedClusterLabels() func(http.Handler) http.Handler {
	path := os.Getenv(allowlistFileEnvVar)
	if path == "" {
		path = defaultAllowlistFilePath
	}
	provider := newAllowlistProvider(path)

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			kind := syntheticRequestKind(r)
			if kind == syntheticNone {
				next.ServeHTTP(w, r)
				return
			}

			labels := provider.labels()
			w.Header().Set("Content-Type", "application/json")
			switch kind {
			case syntheticSeries:
				writeSyntheticSeries(w, labels)
			case syntheticLabelValues:
				writeSyntheticLabelValues(w, labels)
			}
		})
	}
}

type syntheticKind int

const (
	syntheticNone syntheticKind = iota
	syntheticSeries
	syntheticLabelValues
)

// syntheticRequestKind reports whether r targets the synthetic acm_label_names
// metric via the series or label_values endpoint.
func syntheticRequestKind(r *http.Request) syntheticKind {
	path := r.URL.Path
	var kind syntheticKind
	switch {
	case strings.HasSuffix(path, "/api/v1/series"):
		kind = syntheticSeries
	case strings.HasSuffix(path, "/api/v1/label/"+acmLabelNameLabel+"/values"):
		kind = syntheticLabelValues
	default:
		return syntheticNone
	}

	for _, m := range r.URL.Query()["match[]"] {
		if strings.Contains(m, acmLabelNamesMetric) {
			return kind
		}
	}
	return syntheticNone
}

func writeSyntheticLabelValues(w http.ResponseWriter, labels []string) {
	if labels == nil {
		labels = []string{}
	}
	resp := struct {
		Status string   `json:"status"`
		Data   []string `json:"data"`
	}{Status: "success", Data: labels}
	_ = json.NewEncoder(w).Encode(resp)
}

func writeSyntheticSeries(w http.ResponseWriter, labels []string) {
	data := make([]map[string]string, 0, len(labels))
	for _, l := range labels {
		data = append(data, map[string]string{
			"__name__":        acmLabelNamesMetric,
			acmLabelNameLabel: l,
		})
	}
	resp := struct {
		Status string              `json:"status"`
		Data   []map[string]string `json:"data"`
	}{Status: "success", Data: data}
	_ = json.NewEncoder(w).Encode(resp)
}
