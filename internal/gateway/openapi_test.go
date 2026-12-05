package gateway_test

import (
	"bufio"
	"os"
	"regexp"
	"sort"
	"strings"
	"testing"

	"p3/internal/gateway"
	"p3/internal/httpapi"
)

// TestOpenAPI: docs/openapi.yaml and the registered routes match both ways,
// and every request example decodes with the real strict decoder.
func TestOpenAPI(t *testing.T) {
	f, err := os.Open("../../docs/openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	pathRe := regexp.MustCompile(`^  (/[^:]*):\s*$`)
	methodRe := regexp.MustCompile(`^    (get|post|put|delete|patch):\s*$`)
	exampleRe := regexp.MustCompile(`^\s+example: (\{.*\})\s*$`)
	documented := map[string]bool{}
	examples := map[string]string{}
	inPaths, path, route, inBody := false, "", "", false
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		line := sc.Text()
		switch {
		case line == "paths:":
			inPaths = true
		case inPaths && len(line) > 0 && line[0] != ' ' && line[0] != '#':
			inPaths = false
		case !inPaths:
		case pathRe.MatchString(line):
			path = pathRe.FindStringSubmatch(line)[1]
		case methodRe.MatchString(line):
			route = strings.ToUpper(methodRe.FindStringSubmatch(line)[1]) + " " + path
			documented[route], inBody = true, false
		case strings.HasPrefix(line, "      requestBody:"):
			inBody = true
		case strings.HasPrefix(line, "      responses:"):
			inBody = false
		case inBody && exampleRe.MatchString(line):
			examples[route] = exampleRe.FindStringSubmatch(line)[1]
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}

	registered := map[string]bool{}
	for _, r := range (&httpapi.Server{}).Routes() {
		registered[r] = true
	}
	for _, r := range (&gateway.Gateway{}).Routes() {
		registered[r] = true
	}
	var missing, extra []string
	for r := range registered {
		if !documented[r] {
			missing = append(missing, r)
		}
	}
	for r := range documented {
		if !registered[r] {
			extra = append(extra, r)
		}
	}
	sort.Strings(missing)
	sort.Strings(extra)
	for _, r := range missing {
		t.Errorf("registered but not documented: %s", r)
	}
	for _, r := range extra {
		t.Errorf("documented but not registered: %s", r)
	}
	for r := range registered {
		ok, _ := httpapi.DecodeExample(r, []byte(`{}`))
		if ok && examples[r] == "" {
			t.Errorf("%s takes a body but has no request example", r)
		}
	}
	for r, ex := range examples {
		ok, err := httpapi.DecodeExample(r, []byte(ex))
		if !ok {
			t.Errorf("%s: example for a route without a body type", r)
		} else if err != nil {
			t.Errorf("%s: example %s: %v", r, ex, err)
		}
	}
	if len(documented) < 20 {
		t.Fatalf("scanner found only %d routes", len(documented))
	}
}
