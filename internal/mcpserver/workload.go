package mcpserver

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"time"

	"github.com/optimm/Gmeter"
	"github.com/optimm/Gmeter/internal/pacer"
)

const workloadKeyFile = ".workload-key"

type workloadKey struct {
	dir  string
	once sync.Once
	key  []byte
	err  error
}

func (w *workloadKey) fingerprint(cfg gmeter.Config) (string, error) {
	w.once.Do(func() {
		w.key, w.err = readOrCreateWorkloadKey(w.dir)
	})
	if w.err != nil {
		return "", fmt.Errorf("initialize workload fingerprint key: %w", w.err)
	}
	return workloadFingerprint(w.key, cfg)
}

func workloadFingerprint(key []byte, cfg gmeter.Config) (string, error) {
	spec := struct {
		URL, Method   string
		Header        http.Header
		Body          []byte
		GRPC          *gmeter.GRPC
		JourneyDigest *[sha256.Size]byte
		Stages        []pacer.Stage
		Poisson       bool
		Seed          uint64
		Workers       int
		Timeout       time.Duration
		HTTP2         bool
		Insecure      bool
	}{
		URL: cfg.URL, Method: cfg.Method, Header: cfg.Header, Body: cfg.Body, GRPC: cfg.GRPC,
		Stages: loadStages(cfg), Poisson: cfg.Poisson, Workers: effectiveWorkers(cfg),
		Timeout: effectiveTimeout(cfg), HTTP2: cfg.HTTP2,
		Insecure: cfg.TLS != nil && cfg.TLS.InsecureSkipVerify,
	}
	if spec.Method == "" && cfg.GRPC == nil {
		spec.Method = http.MethodGet
	}
	if cfg.Journey != nil {
		spec.JourneyDigest = &cfg.Journey.ContentDigest
	}
	if cfg.Poisson {
		spec.Seed = cfg.Seed
	}
	mac := hmac.New(sha256.New, key)
	if err := json.NewEncoder(mac).Encode(spec); err != nil {
		return "", fmt.Errorf("fingerprint workload: %w", err)
	}
	return "v1:" + hex.EncodeToString(mac.Sum(nil)), nil
}

func effectiveTimeout(cfg gmeter.Config) time.Duration {
	if cfg.Timeout == 0 {
		return 10 * time.Second
	}
	return cfg.Timeout
}

func readOrCreateWorkloadKey(dir string) ([]byte, error) {
	if dir == "" {
		key := make([]byte, sha256.Size)
		rand.Read(key)
		return key, nil
	}
	path := filepath.Join(dir, workloadKeyFile)
	if key, err := readWorkloadKey(path); !os.IsNotExist(err) {
		return key, err
	}
	key := make([]byte, sha256.Size)
	rand.Read(key)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	if err := publishPrivateFile(dir, path, key); err != nil && !os.IsExist(err) {
		return nil, err
	}
	// If another process won the link race, read its key.
	return readWorkloadKey(path)
}

func readWorkloadKey(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	// Windows reports Unix permission bits from the read-only attribute.
	// The key inherits access permissions from the operator's directory there.
	if !info.Mode().IsRegular() || (runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0) {
		return nil, fmt.Errorf("%s must be a regular file with owner-only permissions", workloadKeyFile)
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	key, err := io.ReadAll(io.LimitReader(file, sha256.Size+1))
	if err != nil {
		return nil, err
	}
	if len(key) != sha256.Size {
		return nil, fmt.Errorf("%s must contain %d bytes", workloadKeyFile, sha256.Size)
	}
	return key, nil
}
