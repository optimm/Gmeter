// Package journey compiles scenario files into runner.Journey values: the
// stateful session format of `gmeter journey`. See docs/journeys.md for the
// schema.
//
// A scenario describes one session: a sequence of steps the journey package
// compiles into a runner.JourneyStep each, with the rendering, checks and
// extraction of the step pre-compiled. Rendering uses a restricted template
// language (see template.go), and the journey's feeds are the rows of CSV
// files (see csv.go).
package journey

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/optimm/Gmeter/internal/runner"
)

// Scenario is the strict YAML schema of a scenario file.
type Scenario struct {
	Name  string           `yaml:"name"`
	Seed  uint64           `yaml:"seed,omitempty"`
	Feeds map[string]*Feed `yaml:"feeds,omitempty"`
	Steps []*Step          `yaml:"steps"`
}

// Step is one step of a session.
type Step struct {
	Name      string                  `yaml:"name"`
	Method    string                  `yaml:"method,omitempty"`
	Path      string                  `yaml:"path"`
	Think     string                  `yaml:"think,omitempty"`
	Headers   map[string]string       `yaml:"headers,omitempty"`
	Body      string                  `yaml:"body,omitempty"`
	Check     *CheckSpec              `yaml:"check,omitempty"`
	Extract   map[string]*ExtractSpec `yaml:"extract,omitempty"`
	OnFailure string                  `yaml:"on_failure,omitempty"` // "" or "continue"
}

// CheckSpec is the compiled checks of one step: the response must satisfy
// them, or the session fails at the step.
type CheckSpec struct {
	Status any               `yaml:"status,omitempty"` // a status, a range, or a list of either
	Header map[string]OpSpec `yaml:"header,omitempty"` // header name -> op
	Body   *OpSpec           `yaml:"body,omitempty"`   // the response body
	JSON   map[string]OpSpec `yaml:"json,omitempty"`   // JSON path -> op
}

// OpSpec is one check or check-op: exists, equals or matches.
type OpSpec struct {
	Exists  *bool  `yaml:"exists,omitempty"`
	Equals  any    `yaml:"equals,omitempty"`
	Matches string `yaml:"matches,omitempty"`
}

// ExtractSpec is one extracted value: session var name -> how to read it.
type ExtractSpec struct {
	From     string `yaml:"from"`             // "json", "header" or "regex" (default "json")
	Path     string `yaml:"path"`             // JSON path, header name or regex text
	Group    int    `yaml:"group,omitempty"`  // regex group (regex only)
	Header   string `yaml:"header,omitempty"` // regex: the header to match instead of the body
	Optional bool   `yaml:"optional,omitempty"`
}

// Compile reads the scenario file at path and returns it as a runner.Journey.
// Anything wrong with the file — unknown keys, bad durations, invalid
// templates, bad checks or a missing CSV column — is an error here, before
// any request is sent.
func Compile(path string) (*runner.Journey, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("journey: %w", err)
	}
	defer f.Close()
	source, err := io.ReadAll(io.LimitReader(f, ScenarioMaxFileBytes+1))
	if err != nil {
		return nil, fmt.Errorf("journey: %w", err)
	}
	if len(source) > ScenarioMaxFileBytes {
		return nil, fmt.Errorf("journey %s: the scenario is over %d bytes", path, ScenarioMaxFileBytes)
	}
	sc, err := decodeScenario(bytes.NewReader(source))
	if err != nil {
		return nil, fmt.Errorf("journey %s: %w", filepath.Base(path), err)
	}
	if sc.Name == "" {
		return nil, fmt.Errorf("journey %s: the scenario has no name: give it one with name:", filepath.Base(path))
	}
	if len(sc.Steps) == 0 {
		return nil, fmt.Errorf("journey %s: the scenario has no steps", sc.Name)
	}
	if len(sc.Steps) > runner.MaxLabels {
		return nil, fmt.Errorf("journey %s: the scenario has %d steps, more than the %d the report can show", sc.Name, len(sc.Steps), runner.MaxLabels)
	}
	seen := map[string]bool{}
	for i, s := range sc.Steps {
		if s.Name == "" {
			return nil, fmt.Errorf("journey %s: step %d has no name: name every step", sc.Name, i+1)
		}
		if seen[s.Name] {
			return nil, fmt.Errorf("journey %s: two steps are named %q: step names must be unique", sc.Name, s.Name)
		}
		seen[s.Name] = true
	}
	anyRandom := false
	for _, fd := range sc.Feeds {
		if fd.How == "random" {
			anyRandom = true
		}
	}
	if sc.Seed != 0 && !anyRandom {
		return nil, fmt.Errorf("journey %s: the scenario seed is for select: random feeds", sc.Name)
	}
	feeds := make([]*Feed, 0, len(sc.Feeds))
	for name, fd := range sc.Feeds {
		if fd.Name == "" {
			fd.Name = name
		}
		fd.ScenarioPath, fd.Seed = path, sc.Seed
		if err := fd.load(name); err != nil {
			return nil, err
		}
		feeds = append(feeds, fd)
	}
	c := &compiler{feeds: feeds, feedByName: make(map[string]*Feed, len(feeds))}
	for _, f := range feeds {
		c.feedByName[f.Name] = f
	}
	j := &runner.Journey{Name: sc.Name}
	for _, s := range sc.Steps {
		st, err := c.step(s)
		if err != nil {
			return nil, fmt.Errorf("journey %s: step %s: %w", sc.Name, s.Name, err)
		}
		j.Steps = append(j.Steps, st)
	}
	// Hash the exact source and the feed rows that were loaded for this run.
	// A plan keeps this snapshot even when files change before execution.
	sort.Slice(feeds, func(i, j int) bool { return feeds[i].Name < feeds[j].Name })
	h := sha256.New()
	enc := json.NewEncoder(h)
	if err := enc.Encode(sha256.Sum256(source)); err != nil {
		return nil, err
	}
	for _, feed := range feeds {
		if err := enc.Encode(feed.Name); err != nil {
			return nil, err
		}
		for _, row := range feed.Rows {
			if err := enc.Encode(row); err != nil {
				return nil, err
			}
		}
	}
	h.Sum(j.ContentDigest[:0])
	return j, nil
}

// decodeScenario reads the YAML and refuses unknown fields, so a scenario that
// spells a field wrong fails here rather than being silently ignored.
func decodeScenario(f io.Reader) (*Scenario, error) {
	dec := yaml.NewDecoder(f)
	dec.KnownFields(true)
	var sc Scenario
	if err := dec.Decode(&sc); err != nil {
		return nil, err
	}
	return &sc, nil
}

// Caps on a scenario read by a server for agents: how much of a scenario and
// its feeds an agent can make it read into memory.
const (
	// ScenarioMaxFileBytes caps a scenario file.
	ScenarioMaxFileBytes = 1 << 20 // 1MB
	// FeedRowsLimit caps the rows of one feed read into memory.
	FeedRowsLimit = 10000
	// FeedColumnsLimit caps the columns of one feed read into memory.
	FeedColumnsLimit = 100
	// StepRequestLimit caps one rendered path, header or body.
	StepRequestLimit = 1 << 16 // 64KB
	// MaxExtractedValueLen caps one extracted session variable's length.
	MaxExtractedValueLen = 4096
)

// LoadNamed reads the scenario named in a scenario directory: a file inside
// dir, resolved with a check that it cannot escape the directory, so an agent
// can name a scenario and cannot name another file. With allowRaw set it
// falls back to Compile on the name as given, for an operator who wants raw
// YAML anywhere.
func LoadNamed(dir, name string, allowRaw bool) (*runner.Journey, error) {
	if name == "" {
		return nil, fmt.Errorf("a journey scenario is required: the name of the scenario file in the scenario directory")
	}
	if !allowRaw && filepath.IsAbs(name) {
		return nil, fmt.Errorf("journey %q: an absolute path is not a scenario name: give the file's name in the scenario directory", name)
	}
	path := name
	if !filepath.IsAbs(path) {
		absDir, err := filepath.Abs(dir)
		if err != nil {
			return nil, err
		}
		path = filepath.Join(dir, name)
		absPath, err := filepath.Abs(path)
		if err != nil {
			return nil, err
		}
		if absPath != absDir && !strings.HasPrefix(absPath, absDir+string(filepath.Separator)) {
			return nil, fmt.Errorf("journey %q is not in the scenario directory %s", name, dir)
		}
	}
	return Compile(path)
}
