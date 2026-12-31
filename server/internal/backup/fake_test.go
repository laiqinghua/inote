package backup

import (
	"context"
	"errors"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"inote/server/internal/clock"
	"inote/server/internal/store"
)

var testT0 = time.Date(2026, 12, 30, 8, 0, 0, 123456789, time.UTC)

type fakeObject struct {
	Body        []byte
	Metadata    map[string]string
	ContentType string
	SSE         string
}

type fakeS3 struct {
	mu        sync.Mutex
	objects   map[string]fakeObject
	putErr    error
	getErr    error
	listErr   error
	deleteErr error
	pageSize  int

	// Optional hooks run before the operation; they may block or return an error.
	putHook    func(ctx context.Context, in PutObjectInput) error
	getHook    func(ctx context.Context, key string) error
	listHook   func(ctx context.Context, prefix, token string) error
	deleteHook func(ctx context.Context, key string) error

	putInputs     []PutObjectInput
	getKeys       []string
	deletedKeys   []string
	deleteFailure map[string]bool
	listTokens    []string
	listCalls     int
}

func newFakeS3() *fakeS3 {
	return &fakeS3{
		objects:       make(map[string]fakeObject),
		deleteFailure: make(map[string]bool),
	}
}

func copyMeta(m map[string]string) map[string]string {
	if m == nil {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func (f *fakeS3) PutObject(ctx context.Context, in PutObjectInput) error {
	if f.putHook != nil {
		if err := f.putHook(ctx, in); err != nil {
			return err
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.putErr != nil {
		return f.putErr
	}
	body := append([]byte(nil), in.Body...)
	f.objects[in.Key] = fakeObject{
		Body:        body,
		Metadata:    copyMeta(in.Metadata),
		ContentType: in.ContentType,
		SSE:         in.SSE,
	}
	f.putInputs = append(f.putInputs, PutObjectInput{
		Key:         in.Key,
		Body:        body,
		ContentType: in.ContentType,
		Metadata:    copyMeta(in.Metadata),
		SSE:         in.SSE,
	})
	return nil
}

func (f *fakeS3) GetObject(ctx context.Context, key string) (GetObjectOutput, error) {
	if f.getHook != nil {
		if err := f.getHook(ctx, key); err != nil {
			return GetObjectOutput{}, err
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.getKeys = append(f.getKeys, key)
	if f.getErr != nil {
		return GetObjectOutput{}, f.getErr
	}
	obj, ok := f.objects[key]
	if !ok {
		return GetObjectOutput{}, errors.New("NoSuchKey")
	}
	return GetObjectOutput{
		Body:     append([]byte(nil), obj.Body...),
		Metadata: copyMeta(obj.Metadata),
		Size:     int64(len(obj.Body)),
	}, nil
}

func (f *fakeS3) ListObjectsV2(ctx context.Context, prefix, token string) (ListPage, error) {
	if f.listHook != nil {
		if err := f.listHook(ctx, prefix, token); err != nil {
			return ListPage{}, err
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listCalls++
	f.listTokens = append(f.listTokens, token)
	if f.listErr != nil {
		return ListPage{}, f.listErr
	}
	var keys []string
	for k := range f.objects {
		if strings.HasPrefix(k, prefix) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	start := 0
	if token != "" {
		n, err := strconv.Atoi(token)
		if err != nil || n < 0 || n > len(keys) {
			return ListPage{}, errors.New("invalid continuation token")
		}
		start = n
	}
	pageSize := f.pageSize
	if pageSize <= 0 {
		pageSize = 1000
	}
	end := start + pageSize
	if end > len(keys) {
		end = len(keys)
	}
	page := ListPage{Objects: make([]ListedObject, 0, end-start)}
	for _, k := range keys[start:end] {
		obj := f.objects[k]
		page.Objects = append(page.Objects, ListedObject{Key: k, Size: int64(len(obj.Body))})
	}
	if end < len(keys) {
		page.NextContinuationToken = strconv.Itoa(end)
	}
	return page, nil
}

func (f *fakeS3) DeleteObject(ctx context.Context, key string) error {
	if f.deleteHook != nil {
		if err := f.deleteHook(ctx, key); err != nil {
			return err
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.deleteErr != nil {
		return f.deleteErr
	}
	if f.deleteFailure[key] {
		return errors.New("delete rejected")
	}
	if _, ok := f.objects[key]; !ok {
		return nil
	}
	delete(f.objects, key)
	f.deletedKeys = append(f.deletedKeys, key)
	return nil
}

// Helpers for test assertions.

func (f *fakeS3) addObject(key string, body []byte, metadata map[string]string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.objects[key] = fakeObject{Body: append([]byte(nil), body...), Metadata: copyMeta(metadata)}
}

func (f *fakeS3) getObject(key string) (fakeObject, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	obj, ok := f.objects[key]
	return obj, ok
}

func (f *fakeS3) hasObject(key string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.objects[key]
	return ok
}

func (f *fakeS3) keys() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	keys := make([]string, 0, len(f.objects))
	for k := range f.objects {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func (f *fakeS3) lastPut() (PutObjectInput, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.putInputs) == 0 {
		return PutObjectInput{}, false
	}
	return f.putInputs[len(f.putInputs)-1], true
}

func (f *fakeS3) putCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.putInputs)
}

func (f *fakeS3) deleted() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.deletedKeys...)
}

func (f *fakeS3) getGetKeys() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.getKeys...)
}

// testEnv groups the common fixtures for manager tests.
type testEnv struct {
	mgr     *Manager
	store   *store.Store
	s3      *fakeS3
	clk     *clock.Fake
	cfg     Config
	tmpBase string
}

func newTestManager(t *testing.T, mutate func(*Config)) *testEnv {
	t.Helper()
	clk := clock.NewFake(testT0)
	st, err := store.Open(t.TempDir()+"/inote.db", store.WithClock(clk))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	fake := newFakeS3()
	cfg := Config{
		Enabled:     true,
		Prefix:      "inote/",
		Interval:    24 * time.Hour,
		OnStart:     true,
		KeepDaily:   7,
		KeepWeekly:  4,
		KeepMonthly: 6,
		Timeout:     10 * time.Second,
		AppVersion:  "test-app",
		TempDir:     t.TempDir(),
	}
	if mutate != nil {
		mutate(&cfg)
	}
	mgr, err := New(Options{
		Store:  st,
		S3:     fake,
		Clock:  clk,
		Config: cfg,
	})
	if err != nil {
		t.Fatalf("backup.New: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = mgr.Stop(ctx)
	})
	return &testEnv{mgr: mgr, store: st, s3: fake, clk: clk, cfg: cfg, tmpBase: cfg.TempDir}
}
