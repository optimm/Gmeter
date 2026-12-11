package mcpserver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/optimm/Gmeter/internal/report"
)

var baselineNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

const saveBaselineDescription = `Save an individual completed load report under a stable name.
The name can be used by compare_runs and check_regression across server restarts. Use capture_regression_baseline to save several trials under one name. Both tools require -baseline-dir.
Saved baseline names are immutable; choose a new name for each captured baseline.`

type SaveBaselineInput struct {
	Name  string `json:"name" jsonschema:"a stable name for this saved baseline, such as main or release-2026-11"`
	RunID string `json:"run_id" jsonschema:"the run_id of a completed load test or gate"`
}

type BaselineInfo struct {
	Name       string    `json:"name"`
	RunID      string    `json:"run_id,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
	TrialCount int       `json:"trial_count,omitempty"`
}

type BaselineList struct {
	Baselines []BaselineInfo `json:"baselines"`
}

type savedBaseline struct {
	BaselineInfo
	Summary report.Summary  `json:"summary,omitzero"`
	Trials  []regressionRun `json:"trials,omitempty"`
}

func (b savedBaseline) reports() []regressionRun {
	if len(b.Trials) != 0 {
		return b.Trials
	}
	return []regressionRun{{RunID: b.RunID, Summary: b.Summary}}
}

func (b savedBaseline) valid() bool {
	if len(b.Trials) == 0 {
		return b.RunID != "" && b.TrialCount == 0
	}
	if b.RunID != "" || b.TrialCount != len(b.Trials) || b.TrialCount < 2 || b.TrialCount > maxRegressionTrials {
		return false
	}
	seen := make(map[string]bool, b.TrialCount)
	for _, trial := range b.Trials {
		if trial.RunID == "" || seen[trial.RunID] {
			return false
		}
		seen[trial.RunID] = true
	}
	return true
}

type baselineStore struct {
	dir string
	mu  sync.Mutex
	all map[string]savedBaseline
	err error
}

func newBaselineStore(dir string) *baselineStore {
	s := &baselineStore{dir: dir, all: map[string]savedBaseline{}}
	if dir == "" {
		return s
	}
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return s
	}
	if err != nil {
		s.err = fmt.Errorf("read baseline directory %q: %w", dir, err)
		return s
	}
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".json" {
			continue
		}
		item, err := readSavedBaseline(filepath.Join(dir, entry.Name()))
		if err != nil {
			s.err = err
			return s
		}
		s.all[item.Name] = item
	}
	return s
}

func readSavedBaseline(path string) (savedBaseline, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return savedBaseline{}, fmt.Errorf("read saved baseline %q: %w", path, err)
	}
	var item savedBaseline
	if err := json.Unmarshal(data, &item); err != nil {
		return savedBaseline{}, fmt.Errorf("decode saved baseline %q: %w", path, err)
	}
	if !baselineNamePattern.MatchString(item.Name) || filepath.Base(path) != baselineFilename(item.Name) || !item.valid() {
		return savedBaseline{}, fmt.Errorf("invalid saved baseline %q", path)
	}
	return item, nil
}

func baselineFilename(name string) string {
	h := sha256.Sum256([]byte(name))
	return hex.EncodeToString(h[:]) + ".json"
}

func (s *baselineStore) list() ([]BaselineInfo, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.available(); err != nil {
		return nil, err
	}
	if s.dir == "" {
		return nil, fmt.Errorf("durable baselines are disabled; start Gmeter with -baseline-dir DIR")
	}
	items := make([]BaselineInfo, 0, len(s.all))
	for _, b := range s.all {
		items = append(items, b.BaselineInfo)
	}
	sort.Slice(items, func(i, j int) bool { return items[i].Name < items[j].Name })
	return items, nil
}

func (s *baselineStore) get(name string) (savedBaseline, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.available(); err != nil {
		return savedBaseline{}, false, err
	}
	if s.dir == "" {
		return savedBaseline{}, false, nil
	}
	b, ok := s.all[name]
	if ok || !baselineNamePattern.MatchString(name) {
		return b, ok, nil
	}
	// A separate CLI process may have captured the baseline since startup.
	b, err := readSavedBaseline(filepath.Join(s.dir, baselineFilename(name)))
	if errors.Is(err, os.ErrNotExist) {
		return savedBaseline{}, false, nil
	}
	if err != nil {
		return savedBaseline{}, false, err
	}
	s.all[name] = b
	return b, true, nil
}

func (s *baselineStore) save(name, runID string, summary report.Summary) (BaselineInfo, error) {
	return s.saveTrials(name, []regressionRun{{RunID: runID, Summary: summary}})
}

func (s *baselineStore) saveTrials(name string, trials []regressionRun) (BaselineInfo, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.validateNewName(name); err != nil {
		return BaselineInfo{}, err
	}
	item := savedBaseline{BaselineInfo: BaselineInfo{Name: name, CreatedAt: time.Now().UTC()}}
	if len(trials) == 1 {
		item.RunID, item.Summary = trials[0].RunID, trials[0].Summary
	} else {
		item.TrialCount, item.Trials = len(trials), trials
	}
	if !item.valid() {
		return BaselineInfo{}, fmt.Errorf("invalid run reports for baseline %q", name)
	}
	data, err := json.MarshalIndent(item, "", "  ")
	if err != nil {
		return BaselineInfo{}, fmt.Errorf("encode baseline %q: %w", name, err)
	}
	if err := os.MkdirAll(s.dir, 0700); err != nil {
		return BaselineInfo{}, fmt.Errorf("create baseline directory %q: %w", s.dir, err)
	}
	path := filepath.Join(s.dir, baselineFilename(name))
	if err := publishPrivateFile(s.dir, path, data); err != nil {
		if os.IsExist(err) {
			return BaselineInfo{}, fmt.Errorf("baseline %q already exists; choose another name", name)
		}
		return BaselineInfo{}, fmt.Errorf("save baseline %q: %w", name, err)
	}
	s.all[name] = item
	return item.BaselineInfo, nil
}

func (s *baselineStore) checkNewName(name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.validateNewName(name)
}

// validateNewName requires s.mu to be held. Publication also checks for other processes.
func (s *baselineStore) validateNewName(name string) error {
	if !baselineNamePattern.MatchString(name) {
		return fmt.Errorf("baseline name must start with a letter or number and contain only letters, numbers, dots, underscores or hyphens, up to 64 characters")
	}
	if err := s.available(); err != nil {
		return err
	}
	if s.dir == "" {
		return fmt.Errorf("durable baselines are disabled; start Gmeter with -baseline-dir DIR")
	}
	if _, exists := s.all[name]; exists {
		return fmt.Errorf("baseline %q already exists; choose another name", name)
	}
	return nil
}

// publishPrivateFile publishes a complete owner-only file without replacing
// a file another process has already written.
func publishPrivateFile(dir, path string, data []byte) error {
	return writePrivateFile(dir, path, data, os.Link)
}

func writePrivateFile(dir, path string, data []byte, publish func(string, string) error) error {
	temp, err := os.CreateTemp(dir, ".gmeter-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(temp.Name())
	defer temp.Close()
	if _, err := temp.Write(data); err != nil {
		return err
	}
	if err := temp.Sync(); err != nil {
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	return publish(temp.Name(), path)
}
func (s *baselineStore) available() error {
	if s.err != nil {
		return s.err
	}
	return nil
}

func (s *service) saveBaseline(ctx context.Context, req *mcp.CallToolRequest, in SaveBaselineInput) (*mcp.CallToolResult, BaselineInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, BaselineInfo{}, err
	}
	summary, ok, err := s.runs.get(in.RunID)
	if err != nil {
		return nil, BaselineInfo{}, err
	}
	if !ok {
		return nil, BaselineInfo{}, fmt.Errorf("no report for run %q: use get_run to check its state", in.RunID)
	}
	if summary.Run.Incomplete {
		return nil, BaselineInfo{}, fmt.Errorf("run %q is incomplete; save a completed run as a baseline", in.RunID)
	}
	info, err := s.baselines.save(in.Name, in.RunID, summary)
	return nil, info, err
}

func (s *service) listBaselines(ctx context.Context, req *mcp.CallToolRequest, in struct{}) (*mcp.CallToolResult, BaselineList, error) {
	if err := ctx.Err(); err != nil {
		return nil, BaselineList{}, err
	}
	items, err := s.baselines.list()
	return nil, BaselineList{Baselines: items}, err
}
