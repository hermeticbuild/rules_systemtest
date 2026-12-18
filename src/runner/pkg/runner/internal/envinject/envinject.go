// Package envinject is the single core helper that turns endpoints into the
// <PREFIX>_<NAME>_HOST/PORT env vars injected into the test command.
//
// TODO(injection-strategy): env vars are currently the only way the runner
// delivers fixture info (ports, and in the future DB tables, etc.) to the test.
// Make the delivery mechanism configurable so a test can instead read all of it
// from a JSON file whose path is handed in via a single env var (e.g.
// SYSTEMTEST_FIXTURES_JSON). Env-var injection stays the default; the JSON file
// is an opt-in alternative that scales past what is ergonomic to express as
// flat env vars. Applies to both this built-in path and extension-supplied
// outputs. Not implemented yet.
package envinject

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// PortsSchemaID is the schema_id a fixture output's SchemaBlob must carry for
// the runner to treat it as port endpoints (see CONTRACT.md "Env
// injection").
const PortsSchemaID = "systemtest.ports"

// Endpoint is one reachable host:port belonging to a fixture.
type Endpoint struct {
	FixtureName string
	Name        string
	Host        string
	Port        int
}

// portsSchema mirrors the JSON contents of a systemtest.ports output.
type portsSchema struct {
	Ports []portEntry `json:"ports"`
}

type portEntry struct {
	Name     string `json:"name"`
	Protocol string `json:"protocol"`
	Host     string `json:"host"`
	Port     int    `json:"port"`
}

// nonAlnum matches runs of characters that aren't ASCII letters or digits,
// for sanitizing fixture/port names into env-var name fragments.
var nonAlnum = regexp.MustCompile(`[^A-Za-z0-9]+`)

// envFragment uppercases s and collapses every run of non-alphanumeric
// characters to a single underscore, matching CONTRACT.md's "uppercased,
// non-alnum -> '_' sanitized" rule for both the fixture-name prefix and each
// port name.
func envFragment(s string) string {
	return strings.ToUpper(nonAlnum.ReplaceAllString(s, "_"))
}

// EnvFor builds <PREFIX>_<NAME>_HOST/PORT for every endpoint. Two endpoints
// that resolve to the same env-var key are a hard error.
func EnvFor(eps []Endpoint) (map[string]string, error) {
	env := make(map[string]string, 2*len(eps))
	set := func(key, val string, ep Endpoint) error {
		if _, dup := env[key]; dup {
			return fmt.Errorf("fixture %q port %q: duplicate env var %s", ep.FixtureName, ep.Name, key)
		}
		env[key] = val
		return nil
	}
	for _, ep := range eps {
		base := envFragment(ep.FixtureName) + "_" + envFragment(ep.Name)
		if err := set(base+"_HOST", ep.Host, ep); err != nil {
			return nil, err
		}
		if err := set(base+"_PORT", strconv.Itoa(ep.Port), ep); err != nil {
			return nil, err
		}
	}
	return env, nil
}

// PortsFromBlob parses the JSON contents of a systemtest.ports SchemaBlob
// into direct endpoints for fixtureName.
func PortsFromBlob(fixtureName string, contents []byte) ([]Endpoint, error) {
	var parsed portsSchema
	if err := json.Unmarshal(contents, &parsed); err != nil {
		return nil, fmt.Errorf("parsing %s: %w", PortsSchemaID, err)
	}
	eps := make([]Endpoint, 0, len(parsed.Ports))
	for _, p := range parsed.Ports {
		eps = append(eps, Endpoint{FixtureName: fixtureName, Name: p.Name, Host: p.Host, Port: p.Port})
	}
	return eps, nil
}
