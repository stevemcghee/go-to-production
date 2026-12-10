// Written by Gemini CLI
// This file is licensed under the MIT License.
// See the LICENSE file for details.

package connectivity

import (
	"context"
	"crypto/tls"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

const (
	defaultLogPath         = "/tmp/connectivity.jsonl"
	defaultInterval        = time.Minute
	defaultTimeout         = 10 * time.Second
	defaultInitialDelay    = 2 * time.Second
	defaultMetadataBaseURL = "http://169.254.169.254"
	defaultMetadataDNSURL  = "http://metadata.google.internal"
)

var (
	// ProbeUp tracks whether the last connectivity probe for a target succeeded (1) or failed (0).
	ProbeUp = promauto.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "connectivity_probe_up",
			Help: "Whether the last connectivity probe succeeded (1 = up, 0 = down)",
		},
		[]string{"target", "layer"},
	)

	// ProbeDurationSeconds records the wall-clock duration of the last probe for a target.
	ProbeDurationSeconds = promauto.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "connectivity_probe_duration_seconds",
			Help: "Duration of the last connectivity probe in seconds",
		},
		[]string{"target", "layer"},
	)
)

// Config controls the background connectivity prober.
type Config struct {
	LogPath         string        // Path to local JSONL file ("disabled" turns probing off)
	Interval        time.Duration // Cadence between probe sweeps (default 1m)
	Timeout         time.Duration // Per-probe timeout (default 10s)
	InitialDelay    time.Duration // Delay before first sweep so local HTTP server can bind
	MaxLogBytes     int64         // Max bytes before rotating log file (default 10 MiB)
	MaxLogBackups   int           // Rotated backup files to retain (default 3)
	Port            string        // Local HTTP server port for localhost probe
	ProjectID       string        // GCP project ID for GCP service probes
	GCSBucket       string        // Optional GCS bucket name for storage probe
	SecretName      string        // Optional Secret Manager version path for secretmanager probe
	ExtraURLs       string        // Optional comma-separated "name=url" custom probes
	DBPrimary       *sql.DB       // Optional primary Cloud SQL pool
	DBReplica       *sql.DB       // Optional read replica Cloud SQL pool
	MetadataBaseURL string        // Override for tests (default http://169.254.169.254)
	MetadataDNSURL  string        // Override for tests (default http://metadata.google.internal)
}

// ConfigFromEnv builds a Config from environment variables with safe defaults.
func ConfigFromEnv(projectID, port, secretName string, dbPrimary, dbReplica *sql.DB) Config {
	logPath := os.Getenv("CONNECTIVITY_LOG_PATH")
	if logPath == "" {
		logPath = defaultLogPath
	}

	interval := defaultInterval
	if raw := os.Getenv("CONNECTIVITY_INTERVAL"); raw != "" {
		if d, err := time.ParseDuration(raw); err == nil && d > 0 {
			interval = d
		} else {
			slog.Warn("Invalid CONNECTIVITY_INTERVAL, using default", "value", raw, "default", defaultInterval)
		}
	}

	timeout := defaultTimeout
	if raw := os.Getenv("CONNECTIVITY_TIMEOUT"); raw != "" {
		if d, err := time.ParseDuration(raw); err == nil && d > 0 {
			timeout = d
		} else {
			slog.Warn("Invalid CONNECTIVITY_TIMEOUT, using default", "value", raw, "default", defaultTimeout)
		}
	}

	if port == "" {
		port = "8080"
	}

	return Config{
		LogPath:         logPath,
		Interval:        interval,
		Timeout:         timeout,
		InitialDelay:    defaultInitialDelay,
		MaxLogBytes:     defaultMaxLogBytes,
		MaxLogBackups:   defaultMaxLogBackups,
		Port:            port,
		ProjectID:       projectID,
		GCSBucket:       os.Getenv("CONNECTIVITY_GCS_BUCKET"),
		SecretName:      secretName,
		ExtraURLs:       os.Getenv("CONNECTIVITY_EXTRA_URLS"),
		DBPrimary:       dbPrimary,
		DBReplica:       dbReplica,
		MetadataBaseURL: defaultMetadataBaseURL,
		MetadataDNSURL:  defaultMetadataDNSURL,
	}
}

// Probe defines a single connectivity check.
type Probe struct {
	Name        string
	Layer       string
	Protocol    string
	Endpoint    string
	Headers     map[string]string
	UseGCPToken bool
	CustomRun   func(ctx context.Context) ProbeResult
}

// ProbeResult is serialized as one JSON line per probe per sweep.
type ProbeResult struct {
	Timestamp  string  `json:"timestamp"`
	Region     string  `json:"region,omitempty"`
	Cluster    string  `json:"cluster,omitempty"`
	Hostname   string  `json:"hostname,omitempty"`
	Target     string  `json:"target"`
	Layer      string  `json:"layer"`
	Protocol   string  `json:"protocol"`
	Endpoint   string  `json:"endpoint"`
	OK         bool    `json:"ok"`
	HTTPStatus int     `json:"http_status,omitempty"`
	ResolvedIP string  `json:"resolved_ip,omitempty"`
	TLSVersion string  `json:"tls_version,omitempty"`
	DNSMs      float64 `json:"dns_ms,omitempty"`
	TCPMs      float64 `json:"tcp_ms,omitempty"`
	TLSMs      float64 `json:"tls_ms,omitempty"`
	TTFBMs     float64 `json:"ttfb_ms,omitempty"`
	TotalMs    float64 `json:"total_ms"`
	ErrorClass string  `json:"error_class,omitempty"`
	Error      string  `json:"error,omitempty"`
}

// Runner executes connectivity probes periodically and writes JSONL records to disk.
type Runner struct {
	cfg      Config
	probes   []Probe
	writer   *RotatingFileWriter
	region   string
	cluster  string
	hostname string

	cancel context.CancelFunc
	done   chan struct{}
}

// DefaultProbes returns the multi-layer probe matrix covering loopback, host
// metadata (IP and DNS), public internet (two ASNs), and GCP services.
func DefaultProbes(cfg Config) []Probe {
	metaIP := cfg.MetadataBaseURL
	if metaIP == "" {
		metaIP = defaultMetadataBaseURL
	}
	metaDNS := cfg.MetadataDNSURL
	if metaDNS == "" {
		metaDNS = defaultMetadataDNSURL
	}
	port := cfg.Port
	if port == "" {
		port = "8080"
	}

	probes := []Probe{
		{
			Name:     "localhost",
			Layer:    "loopback",
			Protocol: "http",
			Endpoint: fmt.Sprintf("http://127.0.0.1:%s/healthz", port),
		},
		{
			Name:     "metadata_ip",
			Layer:    "link_local",
			Protocol: "http",
			Endpoint: strings.TrimRight(metaIP, "/") + "/computeMetadata/v1/instance/zone",
			Headers:  map[string]string{"Metadata-Flavor": "Google"},
		},
		{
			Name:     "metadata_dns",
			Layer:    "link_local_dns",
			Protocol: "http",
			Endpoint: strings.TrimRight(metaDNS, "/") + "/computeMetadata/v1/instance/zone",
			Headers:  map[string]string{"Metadata-Flavor": "Google"},
		},
		{
			Name:     "dns_8888",
			Layer:    "internet_google",
			Protocol: "https",
			Endpoint: "https://8.8.8.8/dns-query?name=googleapis.com&type=A",
			Headers:  map[string]string{"Accept": "application/dns-json"},
		},
		{
			Name:     "dns_1111",
			Layer:    "internet_cloudflare",
			Protocol: "https",
			Endpoint: "https://1.1.1.1/dns-query?name=googleapis.com&type=A",
			Headers:  map[string]string{"Accept": "application/dns-json"},
		},
		{
			Name:     "gcp_metadata_token",
			Layer:    "gcp_auth",
			Protocol: "http",
			Endpoint: strings.TrimRight(metaIP, "/") + "/computeMetadata/v1/instance/service-accounts/default/token",
			Headers:  map[string]string{"Metadata-Flavor": "Google"},
		},
		{
			Name:     "gcp_oauth2",
			Layer:    "gcp_auth",
			Protocol: "https",
			Endpoint: "https://www.googleapis.com/oauth2/v3/certs",
		},
		{
			Name:     "gcp_logging",
			Layer:    "gcp_api",
			Protocol: "https",
			Endpoint: "https://logging.googleapis.com/$discovery/rest?version=v2",
		},
	}

	// Cloud Storage: bucket metadata if configured, otherwise fast GFE 204 endpoint.
	if cfg.GCSBucket != "" {
		probes = append(probes, Probe{
			Name:        "gcp_storage",
			Layer:       "gcp_api",
			Protocol:    "https",
			Endpoint:    fmt.Sprintf("https://storage.googleapis.com/storage/v1/b/%s", url.PathEscape(cfg.GCSBucket)),
			UseGCPToken: true,
		})
	} else {
		probes = append(probes, Probe{
			Name:     "gcp_storage",
			Layer:    "gcp_api",
			Protocol: "https",
			Endpoint: "https://storage.googleapis.com/generate_204",
		})
	}

	// BigQuery: authenticated dataset list when running with a real GCP project ID.
	if cfg.ProjectID != "" && cfg.ProjectID != "local-dev" {
		probes = append(probes, Probe{
			Name:        "gcp_bigquery",
			Layer:       "gcp_api",
			Protocol:    "https",
			Endpoint:    fmt.Sprintf("https://bigquery.googleapis.com/bigquery/v2/projects/%s/datasets?maxResults=1", url.PathEscape(cfg.ProjectID)),
			UseGCPToken: true,
		})
	} else {
		probes = append(probes, Probe{
			Name:     "gcp_bigquery",
			Layer:    "gcp_api",
			Protocol: "https",
			Endpoint: "https://bigquery.googleapis.com/$discovery/rest?version=v2",
		})
	}

	// Secret Manager: exercises existing roles/secretmanager.secretAccessor grant (response discarded).
	if cfg.SecretName != "" && cfg.ProjectID != "" && cfg.ProjectID != "local-dev" {
		probes = append(probes, Probe{
			Name:        "gcp_secretmanager",
			Layer:       "gcp_api",
			Protocol:    "https",
			Endpoint:    fmt.Sprintf("https://secretmanager.googleapis.com/v1/%s:access", strings.TrimLeft(cfg.SecretName, "/")),
			UseGCPToken: true,
		})
	}

	// Cloud SQL: exercises cloud-sql-proxy sidecar and detects half-open pooled TCP connections.
	if cfg.DBPrimary != nil {
		db := cfg.DBPrimary
		probes = append(probes, Probe{
			Name:     "gcp_cloudsql_primary",
			Layer:    "gcp_sql",
			Protocol: "sql",
			Endpoint: "cloudsql://primary",
			CustomRun: func(ctx context.Context) ProbeResult {
				return runSQLProbe(ctx, "gcp_cloudsql_primary", "gcp_sql", "cloudsql://primary", db)
			},
		})
	}
	if cfg.DBReplica != nil && cfg.DBReplica != cfg.DBPrimary {
		db := cfg.DBReplica
		probes = append(probes, Probe{
			Name:     "gcp_cloudsql_replica",
			Layer:    "gcp_sql",
			Protocol: "sql",
			Endpoint: "cloudsql://replica",
			CustomRun: func(ctx context.Context) ProbeResult {
				return runSQLProbe(ctx, "gcp_cloudsql_replica", "gcp_sql", "cloudsql://replica", db)
			},
		})
	}

	probes = append(probes, ParseExtraURLs(cfg.ExtraURLs)...)
	return probes
}

// ParseExtraURLs parses a comma-separated list of "name=url" entries into probes.
func ParseExtraURLs(raw string) []Probe {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var out []Probe
	for _, entry := range strings.Split(raw, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		name, rawURL, ok := strings.Cut(entry, "=")
		if !ok {
			slog.Warn("Skipping malformed CONNECTIVITY_EXTRA_URLS entry (expected name=url)", "entry", entry)
			continue
		}
		name = strings.TrimSpace(name)
		rawURL = strings.TrimSpace(rawURL)
		parsed, err := url.Parse(rawURL)
		if err != nil || name == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
			slog.Warn("Skipping invalid CONNECTIVITY_EXTRA_URLS entry", "name", name, "url", rawURL)
			continue
		}
		out = append(out, Probe{
			Name:     name,
			Layer:    "custom",
			Protocol: parsed.Scheme,
			Endpoint: rawURL,
		})
	}
	return out
}

// NewRunner constructs a Runner without starting its background loop.
func NewRunner(cfg Config, probes []Probe) (*Runner, error) {
	if cfg.Timeout <= 0 {
		cfg.Timeout = defaultTimeout
	}
	if cfg.Interval <= 0 {
		cfg.Interval = defaultInterval
	}
	writer, err := NewRotatingFileWriter(cfg.LogPath, cfg.MaxLogBytes, cfg.MaxLogBackups)
	if err != nil {
		return nil, err
	}
	hostname, _ := os.Hostname()
	return &Runner{
		cfg:      cfg,
		probes:   probes,
		writer:   writer,
		region:   os.Getenv("REGION"),
		cluster:  os.Getenv("CLUSTER_NAME"),
		hostname: hostname,
	}, nil
}

// Start creates and starts the background connectivity prober. If cfg.LogPath
// is "disabled", Start returns (nil, nil).
func Start(parentCtx context.Context, cfg Config) (*Runner, error) {
	if strings.EqualFold(strings.TrimSpace(cfg.LogPath), "disabled") {
		slog.Info("Connectivity prober disabled via CONNECTIVITY_LOG_PATH=disabled")
		return nil, nil
	}

	r, err := NewRunner(cfg, DefaultProbes(cfg))
	if err != nil {
		return nil, err
	}

	ctx, cancel := context.WithCancel(parentCtx)
	r.cancel = cancel
	r.done = make(chan struct{})

	slog.Info("Starting connectivity prober",
		"log_path", cfg.LogPath,
		"interval", cfg.Interval.String(),
		"timeout", cfg.Timeout.String(),
		"probes", len(r.probes),
	)

	go r.loop(ctx)
	return r, nil
}

// Stop halts the background loop and closes the local log file.
func (r *Runner) Stop() {
	if r == nil {
		return
	}
	if r.cancel != nil {
		r.cancel()
	}
	if r.done != nil {
		<-r.done
	}
	if r.writer != nil {
		if err := r.writer.Close(); err != nil {
			slog.Warn("Failed to close connectivity log file", "error", err)
		}
	}
}

func (r *Runner) loop(ctx context.Context) {
	defer close(r.done)

	if r.cfg.InitialDelay > 0 {
		timer := time.NewTimer(r.cfg.InitialDelay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}

	r.RunOnce(ctx)

	ticker := time.NewTicker(r.cfg.Interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			r.RunOnce(ctx)
		}
	}
}

// RunOnce executes all configured probes in parallel, updates Prometheus gauges,
// and appends one JSONL record per probe to the local log file.
func (r *Runner) RunOnce(ctx context.Context) []ProbeResult {
	token := r.fetchMetadataToken(ctx)

	results := make([]ProbeResult, len(r.probes))
	var wg sync.WaitGroup
	for i, p := range r.probes {
		wg.Add(1)
		go func(idx int, probe Probe) {
			defer wg.Done()
			probeCtx, cancel := context.WithTimeout(ctx, r.cfg.Timeout)
			defer cancel()

			var res ProbeResult
			if probe.CustomRun != nil {
				res = probe.CustomRun(probeCtx)
			} else {
				res = runHTTPProbe(probeCtx, probe, token)
			}
			res.Region = r.region
			res.Cluster = r.cluster
			res.Hostname = r.hostname
			results[idx] = res
		}(i, p)
	}
	wg.Wait()

	failed := 0
	for _, res := range results {
		if res.OK {
			ProbeUp.WithLabelValues(res.Target, res.Layer).Set(1)
		} else {
			ProbeUp.WithLabelValues(res.Target, res.Layer).Set(0)
			failed++
		}
		ProbeDurationSeconds.WithLabelValues(res.Target, res.Layer).Set(res.TotalMs / 1000.0)

		line, err := json.Marshal(res)
		if err != nil {
			slog.Error("Failed to marshal connectivity probe result", "target", res.Target, "error", err)
			continue
		}
		if err := r.writer.WriteLine(line); err != nil {
			slog.Error("Failed to write connectivity probe log", "target", res.Target, "error", err)
		}
	}

	if failed > 0 {
		slog.Warn("Connectivity sweep completed with failures", "total", len(results), "failed", failed)
	}
	return results
}

func (r *Runner) fetchMetadataToken(ctx context.Context) string {
	needsToken := false
	for _, p := range r.probes {
		if p.UseGCPToken {
			needsToken = true
			break
		}
	}
	if !needsToken {
		return ""
	}

	metaBase := r.cfg.MetadataBaseURL
	if metaBase == "" {
		metaBase = defaultMetadataBaseURL
	}
	tokenURL := strings.TrimRight(metaBase, "/") + "/computeMetadata/v1/instance/service-accounts/default/token"

	tokenCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(tokenCtx, http.MethodGet, tokenURL, nil)
	if err != nil {
		return ""
	}
	req.Header.Set("Metadata-Flavor", "Google")

	client := &http.Client{
		Transport: &http.Transport{
			DisableKeepAlives: true,
			TLSClientConfig:   &tls.Config{MinVersion: tls.VersionTLS12},
		},
	}
	// #nosec G107 -- URL is GCE metadata server token endpoint (or test override)
	resp, err := client.Do(req)
	if err != nil {
		return ""
	}
	defer func() {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}()
	if resp.StatusCode != http.StatusOK {
		return ""
	}

	var payload struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 16*1024)).Decode(&payload); err != nil {
		return ""
	}
	return payload.AccessToken
}

func runHTTPProbe(ctx context.Context, probe Probe, bearerToken string) ProbeResult {
	start := time.Now().UTC()
	res := ProbeResult{
		Timestamp: start.Format(time.RFC3339Nano),
		Target:    probe.Name,
		Layer:     probe.Layer,
		Protocol:  probe.Protocol,
		Endpoint:  probe.Endpoint,
	}

	var (
		mu                                           sync.Mutex
		dnsStart, dnsDone                            time.Time
		connectStart, connectDone                    time.Time
		tlsStart, tlsDone                            time.Time
		wroteReq, firstByte                          time.Time
		resolvedIP, tlsVersion                       string
	)

	trace := &httptrace.ClientTrace{
		DNSStart: func(httptrace.DNSStartInfo) {
			mu.Lock()
			dnsStart = time.Now()
			mu.Unlock()
		},
		DNSDone: func(httptrace.DNSDoneInfo) {
			mu.Lock()
			dnsDone = time.Now()
			mu.Unlock()
		},
		ConnectStart: func(_, _ string) {
			mu.Lock()
			connectStart = time.Now()
			mu.Unlock()
		},
		ConnectDone: func(_, addr string, err error) {
			mu.Lock()
			connectDone = time.Now()
			if err == nil && addr != "" {
				if host, _, splitErr := net.SplitHostPort(addr); splitErr == nil {
					resolvedIP = host
				} else {
					resolvedIP = addr
				}
			}
			mu.Unlock()
		},
		TLSHandshakeStart: func() {
			mu.Lock()
			tlsStart = time.Now()
			mu.Unlock()
		},
		TLSHandshakeDone: func(state tls.ConnectionState, err error) {
			mu.Lock()
			tlsDone = time.Now()
			if err == nil {
				tlsVersion = tls.VersionName(state.Version)
			}
			mu.Unlock()
		},
		WroteRequest: func(httptrace.WroteRequestInfo) {
			mu.Lock()
			wroteReq = time.Now()
			mu.Unlock()
		},
		GotFirstResponseByte: func() {
			mu.Lock()
			firstByte = time.Now()
			mu.Unlock()
		},
	}

	req, err := http.NewRequestWithContext(httptrace.WithClientTrace(ctx, trace), http.MethodGet, probe.Endpoint, nil)
	if err != nil {
		res.TotalMs = elapsedMs(start)
		res.ErrorClass = "request_build"
		res.Error = err.Error()
		return res
	}
	for k, v := range probe.Headers {
		req.Header.Set(k, v)
	}
	if probe.UseGCPToken && bearerToken != "" {
		req.Header.Set("Authorization", "Bearer "+bearerToken)
	}

	// Disable keep-alives so every minute exercises fresh DNS + TCP + TLS handshakes.
	transport := &http.Transport{
		DisableKeepAlives: true,
		TLSClientConfig:   &tls.Config{MinVersion: tls.VersionTLS12},
	}
	client := &http.Client{Transport: transport}

	// #nosec G107 -- URL is from built-in probe list or operator-configured CONNECTIVITY_EXTRA_URLS
	resp, err := client.Do(req)
	res.TotalMs = elapsedMs(start)

	mu.Lock()
	res.ResolvedIP = resolvedIP
	res.TLSVersion = tlsVersion
	if !dnsStart.IsZero() && !dnsDone.IsZero() {
		res.DNSMs = durationMs(dnsDone.Sub(dnsStart))
	}
	if !connectStart.IsZero() && !connectDone.IsZero() {
		res.TCPMs = durationMs(connectDone.Sub(connectStart))
	}
	if !tlsStart.IsZero() && !tlsDone.IsZero() {
		res.TLSMs = durationMs(tlsDone.Sub(tlsStart))
	}
	if !wroteReq.IsZero() && !firstByte.IsZero() {
		res.TTFBMs = durationMs(firstByte.Sub(wroteReq))
	}
	mu.Unlock()

	if err != nil {
		res.ErrorClass = classifyError(err, 0)
		res.Error = err.Error()
		return res
	}
	defer func() {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}()

	res.HTTPStatus = resp.StatusCode
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		res.OK = true
		return res
	}
	res.ErrorClass = classifyError(nil, resp.StatusCode)
	res.Error = fmt.Sprintf("unexpected HTTP status %d", resp.StatusCode)
	return res
}

func runSQLProbe(ctx context.Context, name, layer, endpoint string, db *sql.DB) ProbeResult {
	start := time.Now().UTC()
	res := ProbeResult{
		Timestamp: start.Format(time.RFC3339Nano),
		Target:    name,
		Layer:     layer,
		Protocol:  "sql",
		Endpoint:  endpoint,
	}

	var one int
	err := db.QueryRowContext(ctx, "SELECT 1").Scan(&one)
	res.TotalMs = elapsedMs(start)
	if err != nil {
		res.ErrorClass = classifySQLError(err)
		res.Error = err.Error()
		return res
	}
	res.OK = true
	return res
}

func classifySQLError(err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return "sql_timeout"
	}
	if errors.Is(err, context.Canceled) {
		return "canceled"
	}
	return "sql"
}

func classifyError(err error, statusCode int) string {
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return "timeout"
		}
		if errors.Is(err, context.Canceled) {
			return "canceled"
		}
		var dnsErr *net.DNSError
		if errors.As(err, &dnsErr) {
			return "dns"
		}
		var tlsRecordErr tls.RecordHeaderError
		if errors.As(err, &tlsRecordErr) {
			return "tls"
		}
		msg := strings.ToLower(err.Error())
		if strings.Contains(msg, "tls:") || strings.Contains(msg, "x509:") {
			return "tls"
		}
		var opErr *net.OpError
		if errors.As(err, &opErr) {
			if opErr.Timeout() {
				return "tcp_timeout"
			}
			if opErr.Err != nil {
				opMsg := strings.ToLower(opErr.Err.Error())
				switch {
				case strings.Contains(opMsg, "connection refused"):
					return "tcp_refused"
				case strings.Contains(opMsg, "network is unreachable"), strings.Contains(opMsg, "no route to host"):
					return "network_unreachable"
				}
			}
			return "net_op"
		}
		return "other"
	}

	switch {
	case statusCode == http.StatusUnauthorized || statusCode == http.StatusForbidden:
		return "auth"
	case statusCode >= 500:
		return "http_5xx"
	case statusCode >= 400:
		return "http_4xx"
	default:
		return "unexpected_status"
	}
}

func elapsedMs(start time.Time) float64 {
	return durationMs(time.Since(start))
}

func durationMs(d time.Duration) float64 {
	return float64(d.Microseconds()) / 1000.0
}
