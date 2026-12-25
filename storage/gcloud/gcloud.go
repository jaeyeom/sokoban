package gcloud

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"sync"
	"time"

	"cloud.google.com/go/storage"
	"github.com/jaeyeom/sokoban/logic"
	"google.golang.org/api/googleapi"
)

const defaultIOTimeout = 30 * time.Second

// ErrStorageClosed is returned when an operation is attempted on a closed DelayedStorage.
var ErrStorageClosed = errors.New("storage closed")

// ReadWriteFactory represents a factory that creates a reader and a writer.
type ReadWriteFactory interface {
	NewReader(ctx context.Context) (io.ReadCloser, error)
	NewWriter(ctx context.Context) io.WriteCloser
}

// Storage represents a storage.
type Storage struct {
	rwf ReadWriteFactory
}

// NewStorage creates a new storage.
func NewStorage(rwf ReadWriteFactory) *Storage {
	return &Storage{rwf: rwf}
}

// Save saves the game state.
func (s *Storage) Save(gs logic.GameState) error {
	b, err := json.Marshal(&gs)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), defaultIOTimeout)
	defer cancel()

	w := s.rwf.NewWriter(ctx)
	ww := gzip.NewWriter(w)
	n, err := ww.Write(b)
	if err != nil {
		// Cancel before closing so GCS aborts the upload instead of committing partial data.
		cancel()
		_ = ww.Close()
		_ = w.Close()
		return err
	}
	if err := ww.Close(); err != nil {
		cancel()
		_ = w.Close()
		return err
	}
	if err := w.Close(); err != nil {
		return err
	}
	log.Printf("wrote %d bytes", n)
	return nil
}

// Load loads the game state.
func (s *Storage) Load() (logic.GameState, error) {
	ctx, cancel := context.WithTimeout(context.Background(), defaultIOTimeout)
	defer cancel()

	r, err := s.rwf.NewReader(ctx)
	if err != nil {
		if errors.Is(err, storage.ErrObjectNotExist) {
			return logic.GameState{}, logic.ErrNotFound
		}
		return logic.GameState{}, err
	}
	defer func() { _ = r.Close() }()

	rr, err := gzip.NewReader(r)
	if err != nil {
		return logic.GameState{}, err
	}
	defer func() { _ = rr.Close() }()

	var gs logic.GameState
	if err := json.NewDecoder(rr).Decode(&gs); err != nil {
		return logic.GameState{}, err
	}
	return gs, nil
}

// GCSObject represents a Google Cloud Storage object with optimistic
// generation-based concurrency control.
type GCSObject struct {
	client     *storage.Client
	bucket     string
	object     string
	mu         sync.Mutex
	hasGen     bool
	generation int64
}

// NewGCSObject creates a new GCSObject.
func NewGCSObject(client *storage.Client, bucket, object string) *GCSObject {
	return &GCSObject{client: client, bucket: bucket, object: object}
}

// NewReader creates a new reader from the object and records its generation.
func (gcs *GCSObject) NewReader(ctx context.Context) (io.ReadCloser, error) {
	r, err := gcs.client.Bucket(gcs.bucket).Object(gcs.object).NewReader(ctx)
	if err != nil {
		if errors.Is(err, storage.ErrObjectNotExist) {
			gcs.mu.Lock()
			gcs.hasGen = true
			gcs.generation = 0
			gcs.mu.Unlock()
		}
		return nil, err
	}
	gcs.mu.Lock()
	gcs.hasGen = true
	gcs.generation = r.Attrs.Generation
	gcs.mu.Unlock()
	return r, nil
}

// NewWriter creates a conditional writer to the object using the last observed
// generation so concurrent writers cannot silently overwrite newer state.
func (gcs *GCSObject) NewWriter(ctx context.Context) io.WriteCloser {
	log.Printf("writing to %s/%s", gcs.bucket, gcs.object)
	gcs.mu.Lock()
	hasGen := gcs.hasGen
	gen := gcs.generation
	gcs.mu.Unlock()

	obj := gcs.client.Bucket(gcs.bucket).Object(gcs.object)
	if hasGen {
		if gen == 0 {
			obj = obj.If(storage.Conditions{DoesNotExist: true})
		} else {
			obj = obj.If(storage.Conditions{GenerationMatch: gen})
		}
	}
	return &gcsWriter{gcs: gcs, w: obj.NewWriter(ctx)}
}

type gcsWriter struct {
	gcs *GCSObject
	w   *storage.Writer
}

func (gw *gcsWriter) Write(p []byte) (int, error) {
	return gw.w.Write(p)
}

func (gw *gcsWriter) Close() error {
	if err := gw.w.Close(); err != nil {
		if isPreconditionFailed(err) {
			return fmt.Errorf("%w: %v", logic.ErrConflict, err)
		}
		return err
	}
	if attrs := gw.w.Attrs(); attrs != nil {
		gw.gcs.mu.Lock()
		gw.gcs.hasGen = true
		gw.gcs.generation = attrs.Generation
		gw.gcs.mu.Unlock()
	}
	return nil
}

func isPreconditionFailed(err error) bool {
	var apiErr *googleapi.Error
	return errors.As(err, &apiErr) && apiErr.Code == http.StatusPreconditionFailed
}

// DelayedStorage represents a storage with an in-memory snapshot cache.
type DelayedStorage struct {
	storage    logic.Storage
	cache      *logic.InMemoryStorage
	dirty      bool
	hasCache   bool
	loaded     bool
	updateChan chan UpdateRequest
	cancel     context.CancelFunc
	closed     chan struct{}
}

// UpdateRequest represents an update request.
type UpdateRequest struct {
	Save   *logic.GameState
	Load   *logic.GameState
	Reload *logic.GameState
	Flush  bool
	Done   chan struct{}
	result *updateResult
}

type updateResult struct {
	err error
}

// NewUpdateChan creates a new update channel that sends periodic flush requests.
func NewUpdateChan(duration time.Duration) chan UpdateRequest {
	return NewUpdateChanContext(context.Background(), duration)
}

// NewUpdateChanContext creates an update channel that sends periodic flush
// requests until ctx is canceled.
func NewUpdateChanContext(ctx context.Context, duration time.Duration) chan UpdateRequest {
	c := make(chan UpdateRequest)
	go func() {
		ticker := time.NewTicker(duration)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				select {
				case c <- UpdateRequest{Flush: true}:
				case <-ctx.Done():
					return
				}
			}
		}
	}()
	return c
}

// NewDelayedStorage creates a storage that snapshots on Save and flushes that
// snapshot before Save returns. updateChan still flushes a snapshot that has
// not reached storage yet. Use NewUpdateChan or NewUpdateChanContext to create one.
func NewDelayedStorage(ctx context.Context, storage logic.Storage, updateChan chan UpdateRequest) *DelayedStorage {
	runCtx, cancel := context.WithCancel(ctx)
	cache := &logic.InMemoryStorage{}
	ds := &DelayedStorage{
		storage:    storage,
		cache:      cache,
		updateChan: updateChan,
		cancel:     cancel,
		closed:     make(chan struct{}),
	}
	_ = ds.loadFromStorage()
	go ds.run(runCtx)
	return ds
}

// Close stops the background loop of DelayedStorage.
func (ds *DelayedStorage) Close() error {
	ds.cancel()
	<-ds.closed
	return nil
}

func (ds *DelayedStorage) loadFromStorage() error {
	gs, err := ds.storage.Load()
	if err == nil {
		if saveErr := ds.cache.Save(gs); saveErr != nil {
			return saveErr
		}
		ds.hasCache = true
		ds.loaded = true
		ds.dirty = false
		return nil
	}
	if errors.Is(err, logic.ErrNotFound) {
		ds.cache.Stored = nil
		ds.hasCache = false
		ds.loaded = true
		ds.dirty = false
		return logic.ErrNotFound
	}
	return err
}

func (ds *DelayedStorage) run(ctx context.Context) {
	defer close(ds.closed)
	for {
		select {
		case <-ctx.Done():
			return
		case req := <-ds.updateChan:
			var err error
			if req.Save != nil {
				err = ds.saveSnapshot(*req.Save)
			}
			if err == nil && req.Load != nil {
				err = ds.loadInto(req.Load)
			}
			if err == nil && req.Reload != nil {
				err = ds.reloadInto(req.Reload)
			}
			if err == nil && req.Flush {
				err = ds.flush()
			}
			if req.result != nil {
				req.result.err = err
			}
			if req.Done != nil {
				close(req.Done)
			}
		}
	}
}

func (ds *DelayedStorage) saveSnapshot(gs logic.GameState) error {
	if !ds.loaded {
		if err := ds.loadFromStorage(); err != nil && !errors.Is(err, logic.ErrNotFound) {
			return err
		}
	}
	prevStored := append([]byte(nil), ds.cache.Stored...)
	prevHasCache := ds.hasCache

	if err := ds.cache.Save(gs); err != nil {
		return err
	}
	ds.hasCache = true
	ds.dirty = true
	if err := ds.flush(); err != nil {
		if errors.Is(err, logic.ErrConflict) {
			// Underlying storage advanced past our cache; force reload on next Load.
			ds.cache.Stored = nil
			ds.hasCache = false
			ds.loaded = false
			ds.dirty = false
			return err
		}
		// Roll back cache and dirty flag so a background flush never persists a failed Save.
		ds.cache.Stored = prevStored
		ds.hasCache = prevHasCache
		ds.dirty = false
		return err
	}
	return nil
}

func (ds *DelayedStorage) flush() error {
	if !ds.dirty {
		return nil
	}
	gs, err := ds.cache.Load()
	if err != nil {
		return err
	}
	if err := ds.storage.Save(gs); err != nil {
		return err
	}
	ds.dirty = false
	return nil
}

func (ds *DelayedStorage) loadInto(dst *logic.GameState) error {
	if !ds.loaded {
		if err := ds.loadFromStorage(); err != nil {
			return err
		}
	}
	if !ds.hasCache {
		return logic.ErrNotFound
	}
	gs, err := ds.cache.Load()
	if err != nil {
		return err
	}
	*dst = gs
	return nil
}

func (ds *DelayedStorage) reloadInto(dst *logic.GameState) error {
	if err := ds.loadFromStorage(); err != nil {
		return err
	}
	if !ds.hasCache {
		return logic.ErrNotFound
	}
	gs, err := ds.cache.Load()
	if err != nil {
		return err
	}
	*dst = gs
	return nil
}

func (ds *DelayedStorage) send(req UpdateRequest) error {
	select {
	case ds.updateChan <- req:
	case <-ds.closed:
		return ErrStorageClosed
	}
	select {
	case <-req.Done:
		return req.result.err
	case <-ds.closed:
		return ErrStorageClosed
	}
}

func (ds *DelayedStorage) Save(gs logic.GameState) error {
	done := make(chan struct{})
	result := &updateResult{}
	return ds.send(UpdateRequest{Save: &gs, Done: done, result: result})
}

func (ds *DelayedStorage) Load() (logic.GameState, error) {
	done := make(chan struct{})
	result := &updateResult{}
	req := UpdateRequest{Load: &logic.GameState{}, Done: done, result: result}
	if err := ds.send(req); err != nil {
		return logic.GameState{}, err
	}
	return *req.Load, nil
}

// Reload bypasses the cache and fetches the latest state from underlying storage.
func (ds *DelayedStorage) Reload() (logic.GameState, error) {
	done := make(chan struct{})
	result := &updateResult{}
	req := UpdateRequest{Reload: &logic.GameState{}, Done: done, result: result}
	if err := ds.send(req); err != nil {
		return logic.GameState{}, err
	}
	return *req.Reload, nil
}
