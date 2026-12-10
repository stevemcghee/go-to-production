// Written by Gemini CLI
// This file is licensed under the MIT License.
// See the LICENSE file for details.

package connectivity

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

func TestRotatingFileWriter(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "nested", "connectivity.jsonl")

	w, err := NewRotatingFileWriter(logPath, 40, 2)
	if err != nil {
		t.Fatalf("NewRotatingFileWriter failed: %v", err)
	}
	defer func() {
		if err := w.Close(); err != nil {
			t.Errorf("Close failed: %v", err)
		}
	}()

	lines := []string{
		`{"target":"one","ok":true}`,
		`{"target":"two","ok":true}`,
		`{"target":"three","ok":true}`,
		`{"target":"four","ok":true}`,
	}
	for _, line := range lines {
		if err := w.WriteLine([]byte(line)); err != nil {
			t.Fatalf("WriteLine(%q) failed: %v", line, err)
		}
	}

	if _, err := os.Stat(logPath); err != nil {
		t.Fatalf("expected active log file %s: %v", logPath, err)
	}
	if _, err := os.Stat(logPath + ".1"); err != nil {
		t.Fatalf("expected backup .1: %v", err)
	}
	if _, err := os.Stat(logPath + ".2"); err != nil {
		t.Fatalf("expected backup .2: %v", err)
	}
	if _, err := os.Stat(logPath + ".3"); !os.IsNotExist(err) {
		t.Fatalf("expected backup .3 not to exist (maxBackups=2), got err=%v", err)
	}
}

func TestRunnerRunOnceAndJSONLOutput(t *testing.T) {
	// Fake GCE metadata server returning an access token.
	metaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Metadata-Flavor") != "Google" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/token") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"access_token":"test-token-123","expires_in":3600,"token_type":"Bearer"}`))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("projects/123/zones/us-central1-a"))
	}))
	defer metaSrv.Close()

	// Fake GCP API server checking Bearer token and returning different statuses.
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok-auth":
			if r.Header.Get("Authorization") != "Bearer test-token-123" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.WriteHeader(http.StatusOK)
		case "/forbidden":
			w.WriteHeader(http.StatusForbidden)
		case "/server-error":
			w.WriteHeader(http.StatusServiceUnavailable)
		case "/slow":
			select {
			case <-time.After(500 * time.Millisecond):
				w.WriteHeader(http.StatusOK)
			case <-r.Context().Done():
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer apiSrv.Close()

	// Mock primary (healthy) and replica (failing) SQL databases.
	primaryDB, primaryMock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock primary: %v", err)
	}
	defer primaryDB.Close()
	primaryMock.ExpectQuery("SELECT 1").WillReturnRows(sqlmock.NewRows([]string{"1"}).AddRow(1))

	replicaDB, replicaMock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock replica: %v", err)
	}
	defer replicaDB.Close()
	replicaMock.ExpectQuery("SELECT 1").WillReturnError(errors.New("connection reset by peer"))

	logPath := filepath.Join(t.TempDir(), "connectivity.jsonl")
	cfg := Config{
		LogPath:         logPath,
		Interval:        time.Minute,
		Timeout:         150 * time.Millisecond,
		MaxLogBytes:     1024 * 1024,
		MaxLogBackups:   2,
		MetadataBaseURL: metaSrv.URL,
	}

	probes := []Probe{
		{
			Name:        "api_ok_auth",
			Layer:       "gcp_api",
			Protocol:    "http",
			Endpoint:    apiSrv.URL + "/ok-auth",
			UseGCPToken: true,
		},
		{
			Name:     "api_forbidden",
			Layer:    "gcp_api",
			Protocol: "http",
			Endpoint: apiSrv.URL + "/forbidden",
		},
		{
			Name:     "api_503",
			Layer:    "gcp_api",
			Protocol: "http",
			Endpoint: apiSrv.URL + "/server-error",
		},
		{
			Name:     "api_timeout",
			Layer:    "gcp_api",
			Protocol: "http",
			Endpoint: apiSrv.URL + "/slow",
		},
		{
			Name:     "sql_primary",
			Layer:    "gcp_sql",
			Protocol: "sql",
			Endpoint: "cloudsql://primary",
			CustomRun: func(ctx context.Context) ProbeResult {
				return runSQLProbe(ctx, "sql_primary", "gcp_sql", "cloudsql://primary", primaryDB)
			},
		},
		{
			Name:     "sql_replica",
			Layer:    "gcp_sql",
			Protocol: "sql",
			Endpoint: "cloudsql://replica",
			CustomRun: func(ctx context.Context) ProbeResult {
				return runSQLProbe(ctx, "sql_replica", "gcp_sql", "cloudsql://replica", replicaDB)
			},
		},
	}

	runner, err := NewRunner(cfg, probes)
	if err != nil {
		t.Fatalf("NewRunner failed: %v", err)
	}
	defer runner.Stop()

	results := runner.RunOnce(context.Background())
	if len(results) != len(probes) {
		t.Fatalf("got %d results, want %d", len(results), len(probes))
	}

	byTarget := make(map[string]ProbeResult, len(results))
	for _, r := range results {
		byTarget[r.Target] = r
	}

	if !byTarget["api_ok_auth"].OK || byTarget["api_ok_auth"].HTTPStatus != http.StatusOK {
		t.Errorf("api_ok_auth expected OK 200, got %+v", byTarget["api_ok_auth"])
	}
	if byTarget["api_ok_auth"].ResolvedIP == "" {
		t.Errorf("api_ok_auth expected non-empty ResolvedIP, got %+v", byTarget["api_ok_auth"])
	}
	if byTarget["api_forbidden"].OK || byTarget["api_forbidden"].ErrorClass != "auth" {
		t.Errorf("api_forbidden expected error_class=auth, got %+v", byTarget["api_forbidden"])
	}
	if byTarget["api_503"].OK || byTarget["api_503"].ErrorClass != "http_5xx" {
		t.Errorf("api_503 expected error_class=http_5xx, got %+v", byTarget["api_503"])
	}
	if byTarget["api_timeout"].OK || byTarget["api_timeout"].ErrorClass != "timeout" {
		t.Errorf("api_timeout expected error_class=timeout, got %+v", byTarget["api_timeout"])
	}
	if !byTarget["sql_primary"].OK {
		t.Errorf("sql_primary expected OK, got %+v", byTarget["sql_primary"])
	}
	if byTarget["sql_replica"].OK || byTarget["sql_replica"].ErrorClass != "sql" {
		t.Errorf("sql_replica expected error_class=sql, got %+v", byTarget["sql_replica"])
	}

	// Verify JSONL file has one valid JSON record per probe.
	f, err := os.Open(logPath)
	if err != nil {
		t.Fatalf("open log file: %v", err)
	}
	defer f.Close()

	lineCount := 0
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		var rec ProbeResult
		if err := json.Unmarshal(scanner.Bytes(), &rec); err != nil {
			t.Fatalf("invalid JSON line %d: %v", lineCount+1, err)
		}
		if rec.Target == "" || rec.Timestamp == "" {
			t.Errorf("missing target or timestamp in JSONL record: %+v", rec)
		}
		lineCount++
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("scan log file: %v", err)
	}
	if lineCount != len(probes) {
		t.Fatalf("expected %d JSONL lines, got %d", len(probes), lineCount)
	}
}

func TestParseExtraURLs(t *testing.T) {
	raw := "pubsub=https://pubsub.googleapis.com/$discovery/rest?version=v1, bad_entry, ftp=ftp://example.com, custom_http=http://10.0.0.1:8080/ping"
	got := ParseExtraURLs(raw)
	if len(got) != 2 {
		t.Fatalf("expected 2 valid extra probes, got %d: %+v", len(got), got)
	}
	if got[0].Name != "pubsub" || got[0].Protocol != "https" || got[0].Layer != "custom" {
		t.Errorf("unexpected first extra probe: %+v", got[0])
	}
	if got[1].Name != "custom_http" || got[1].Protocol != "http" {
		t.Errorf("unexpected second extra probe: %+v", got[1])
	}
}

func TestStartDisabled(t *testing.T) {
	r, err := Start(context.Background(), Config{LogPath: "disabled"})
	if err != nil {
		t.Fatalf("expected nil error when disabled, got %v", err)
	}
	if r != nil {
		t.Fatalf("expected nil runner when disabled, got %+v", r)
	}
}
