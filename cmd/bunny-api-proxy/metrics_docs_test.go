package main

// The metrics as docs/DEPLOYMENT.md describes them: every name, label and
// value in it exists in the answer of /metrics.

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"runtime/debug"
	"strings"
	"testing"
)

var (
	seriesPattern   = regexp.MustCompile(`(?m)^([a-z_]+)(?:\{(.*)\})? \S+$`)                                // a line of /metrics
	matcherPattern  = regexp.MustCompile(`([a-z_]+)(=~|!~|!=|=)"([^"]*)"`)                                  // a label in a query
	selectorPattern = regexp.MustCompile("([a-zA-Z_][a-zA-Z0-9_:]*)(?:\\{([^{}\n]*)\\}|\\[[0-9]+[smh]\\])") // name{labels} or name[5m]
	ownNamePattern  = regexp.MustCompile(`\bbunny_proxy_[a-z_]+`)
	exprPattern     = regexp.MustCompile(`(?m)^\s+expr: (?:\|\n)?(.*)$`)
)

// scrape causes one request of every kind and returns the series of /metrics:
// name, and labels as name -> value.
func scrape(t *testing.T) []map[string]string {
	t.Helper()
	t.Setenv("BUNNY_API_KEY", matrixMasterKey)
	e := newMatrixEnv(t)
	zone := fmt.Sprintf("/dnszone/%d", e.otherZone)
	for _, role := range allRoles {
		e.do(role, http.MethodGet, zone, "")
	}
	for _, path := range []string{"/health", "/admin", "/no/such/path"} {
		e.do(roleNoKey, http.MethodGet, path, "")
	}
	e.mock.SetNextError(http.StatusUnauthorized, "failed", 1)
	if status, _ := e.do(roleAdmin, http.MethodGet, zone, ""); status != http.StatusBadGateway {
		t.Errorf("failure of bunny.net: status %d, want 502", status)
	}
	_ = e.store.Close()
	if status, _ := e.do(roleNoKey, http.MethodGet, "/ready", ""); status != http.StatusServiceUnavailable {
		t.Errorf("/ready without a database: status %d, want 503", status)
	}

	w := httptest.NewRecorder()
	e.metrics.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	found := seriesPattern.FindAllStringSubmatch(w.Body.String(), -1)
	all := make([]map[string]string, 0, len(found))
	for _, m := range found {
		series := map[string]string{"__name__": m[1]}
		for _, label := range matcherPattern.FindAllStringSubmatch(m[2], -1) {
			series[label[1]] = label[3]
		}
		all = append(all, series)
	}
	return all
}

// matches says if a series has the label with a value that fits.
func matches(series map[string]string, label, op, value string) bool {
	have, ok := series[label]
	if op == "=~" || op == "!~" {
		return ok && regexp.MustCompile("^(?:"+value+")$").MatchString(have)
	}
	return ok && have == value
}

func TestDeploymentDocs_MetricsExist(t *testing.T) {
	series := scrape(t)
	file, err := os.ReadFile("../../docs/DEPLOYMENT.md")
	if err != nil {
		t.Fatal(err)
	}
	doc := string(file)

	// The text may also name a histogram without its _bucket, _sum or _count.
	for _, name := range ownNamePattern.FindAllString(doc, -1) {
		if !anySeries(series, func(s map[string]string) bool {
			return s["__name__"] == name || s["__name__"] == name+"_count"
		}) {
			t.Errorf("no metric %q", name)
		}
	}
	_, monitoring, _ := strings.Cut(doc, "\n### Monitoring with Prometheus\n")
	monitoring, _, found := strings.Cut(monitoring, "\n### Logging Best Practices\n")
	if !found {
		t.Fatal("the sections about metrics have other headings")
	}
	job := regexp.MustCompile(`job_name: '([^']+)'`).FindStringSubmatch(monitoring)
	if job == nil {
		t.Fatal("no job_name in the scrape config")
	}
	// Prometheus itself adds "up", with the name of the job.
	series = append(series, map[string]string{"__name__": "up", "job": job[1]})

	for _, selector := range selectorPattern.FindAllStringSubmatch(monitoring, -1) {
		name := selector[1]
		if !anySeries(series, func(s map[string]string) bool { return s["__name__"] == name }) {
			t.Errorf("%s: no metric %q", selector[0], name)
		}
		for _, m := range matcherPattern.FindAllStringSubmatch(selector[2], -1) {
			// Each alternative of a|b must exist, also in a negated matcher.
			for value := range strings.SplitSeq(m[3], "|") {
				if !anySeries(series, func(s map[string]string) bool {
					return s["__name__"] == name && matches(s, m[1], m[2], value)
				}) {
					t.Errorf("%s: no series of %s has %s with %q", selector[0], name, m[1], value)
				}
			}
		}
	}

	rules := exprPattern.FindAllStringSubmatch(monitoring, -1)
	if len(rules) < 5 {
		t.Errorf("%d alerts found, want at least 5", len(rules))
	}
	for _, rule := range rules {
		if !selectorPattern.MatchString(rule[1]) {
			t.Errorf("no metric found in the alert %s", rule[1])
		}
	}
	// The table of the reasons is complete.
	for _, s := range series {
		if reason := s["reason"]; reason != "" && !strings.Contains(doc, "\n| `"+reason+"` |") {
			t.Errorf("reason %q is not in the documentation", reason)
		}
	}
}

func anySeries(series []map[string]string, ok func(map[string]string) bool) bool {
	for _, s := range series {
		if ok(s) {
			return true
		}
	}
	return false
}

// TestMetrics_Version: the metrics and the log name the same version.
func TestMetrics_Version(t *testing.T) {
	info, _ := debug.ReadBuildInfo()
	want := buildVersion(version, info)
	for _, s := range scrape(t) {
		if s["__name__"] == "bunny_proxy_info" {
			if s["version"] != want {
				t.Errorf("version %q, want %q", s["version"], want)
			}
			return
		}
	}
	t.Error("no bunny_proxy_info")
}
