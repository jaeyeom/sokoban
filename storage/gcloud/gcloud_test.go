package gcloud

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"testing"
	"time"

	"cloud.google.com/go/storage"
	"github.com/jaeyeom/sokoban/logic"
	"google.golang.org/api/googleapi"
)

type InMemoryGCSObject struct {
	Stored map[string][]byte
	Path   string
}

func (im *InMemoryGCSObject) NewReader(ctx context.Context) (io.ReadCloser, error) {
	return io.NopCloser(bytes.NewReader(im.Stored[im.Path])), nil
}

func (im *InMemoryGCSObject) NewWriter(ctx context.Context) io.WriteCloser {
	return &InMemoryGCSWriter{im: im, w: &bytes.Buffer{}}
}

type InMemoryGCSWriter struct {
	im *InMemoryGCSObject
	w  *bytes.Buffer
}

func (imw *InMemoryGCSWriter) Write(p []byte) (n int, err error) {
	return imw.w.Write(p)
}

func (imw *InMemoryGCSWriter) Close() error {
	imw.im.Stored[imw.im.Path] = imw.w.Bytes()
	return nil
}

func ExampleNewStorage() {
	storage := NewStorage(&InMemoryGCSObject{
		Stored: map[string][]byte{},
		Path:   "gs://sokoban/game1.json",
	})
	err := storage.Save(logic.GameState{
		Current: 0,
		Boards: []*logic.Board{
			logic.NewBoardFromStringLines([]string{
				"#####",
				"#.O.#",
				"#.XX#",
				"#*++#",
				"#####",
			}),
		},
	})
	if err != nil {
		panic(err)
	}
	gs2, err := storage.Load()
	if err != nil {
		panic(err)
	}
	fmt.Println("Current Level:", gs2.Current)
	for _, b := range gs2.Boards {
		fmt.Println(b.String())
	}
	// Output:
	// Current Level: 0
	// #####
	// #.O.#
	// #.XX#
	// #*++#
	// #####
}

type CountingStorage struct {
	SaveCount int
	LoadCount int
}

func (cs *CountingStorage) Save(gs logic.GameState) error {
	cs.SaveCount++
	return nil
}

func (cs *CountingStorage) Load() (logic.GameState, error) {
	cs.LoadCount++
	return logic.GameState{}, nil
}

type memoryStorage struct {
	saved   *logic.GameState
	loadErr error
	saveErr error
}

func (m *memoryStorage) Save(gs logic.GameState) error {
	if m.saveErr != nil {
		return m.saveErr
	}
	cp := gs
	m.saved = &cp
	return nil
}

func (m *memoryStorage) Load() (logic.GameState, error) {
	if m.loadErr != nil {
		return logic.GameState{}, m.loadErr
	}
	if m.saved == nil {
		return logic.GameState{}, logic.ErrNotFound
	}
	return *m.saved, nil
}

func TestSaveFlushesSnapshotBeforeReturn(t *testing.T) {
	underlying := &memoryStorage{}
	delayed := NewDelayedStorage(context.Background(), underlying, make(chan UpdateRequest))
	board := logic.NewBoardFromString("#####\n#O..#\n#####")
	board.MovePlayer(logic.East)
	snapshot := board.String()
	if err := delayed.Save(logic.GameState{Current: 3, Boards: []*logic.Board{board}}); err != nil {
		t.Fatal(err)
	}
	board.MovePlayer(logic.East)
	if board.String() == snapshot {
		t.Fatal("board did not change after save")
	}

	other := NewDelayedStorage(context.Background(), underlying, make(chan UpdateRequest))
	loaded, err := other.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if loaded.Current != 3 {
		t.Fatalf("current = %d, want 3", loaded.Current)
	}
	if len(loaded.Boards) != 1 || loaded.Boards[0].String() != snapshot {
		got := ""
		if len(loaded.Boards) == 1 {
			got = loaded.Boards[0].String()
		}
		t.Fatalf("loaded board\n%swant\n%s", got, snapshot)
	}
	if loaded.Boards[0].UndoPlayerMove().Dir != logic.East {
		t.Fatal("saved history was not the move from before Save")
	}
}

func TestDelayedLoadReturnsMissingObject(t *testing.T) {
	delayed := NewDelayedStorage(context.Background(), &memoryStorage{}, make(chan UpdateRequest))
	_, err := delayed.Load()
	if !errors.Is(err, logic.ErrNotFound) {
		t.Fatalf("Load err = %v, want ErrNotFound", err)
	}
}

func TestDelayedLoadReturnsOtherErrors(t *testing.T) {
	boom := errors.New("gcs down")
	delayed := NewDelayedStorage(context.Background(), &memoryStorage{loadErr: boom}, make(chan UpdateRequest))
	_, err := delayed.Load()
	if !errors.Is(err, boom) {
		t.Fatalf("Load err = %v, want gcs down", err)
	}
}

func TestSaveReturnsFlushError(t *testing.T) {
	boom := errors.New("write failed")
	delayed := NewDelayedStorage(context.Background(), &memoryStorage{saveErr: boom}, make(chan UpdateRequest))
	err := delayed.Save(logic.GameState{Current: 1})
	if !errors.Is(err, boom) {
		t.Fatalf("Save err = %v, want write failed", err)
	}
}

type gcsStub struct {
	readErr error
}

func (g gcsStub) NewReader(ctx context.Context) (io.ReadCloser, error) {
	return nil, g.readErr
}

func (g gcsStub) NewWriter(ctx context.Context) io.WriteCloser {
	return nopWriteCloser{io.Discard}
}

type nopWriteCloser struct{ io.Writer }

func (nopWriteCloser) Close() error { return nil }

func TestStorageLoadMissingObject(t *testing.T) {
	_, err := NewStorage(gcsStub{readErr: storage.ErrObjectNotExist}).Load()
	if !errors.Is(err, logic.ErrNotFound) {
		t.Fatalf("Load err = %v, want ErrNotFound", err)
	}
}

func TestDelayedStorage(t *testing.T) {
	storage := &CountingStorage{}
	if err := storage.Save(logic.GameState{}); err != nil {
		t.Fatal(err)
	}
	if storage.SaveCount != 1 {
		t.Errorf("SaveCount = %d, want 1", storage.SaveCount)
	}
	updateChan := make(chan UpdateRequest)
	delayedStorage := NewDelayedStorage(context.Background(), storage, updateChan)
	defer func() { _ = delayedStorage.Close() }()
	if err := delayedStorage.Save(logic.GameState{}); err != nil {
		t.Fatal(err)
	}
	if storage.SaveCount != 2 {
		t.Errorf("SaveCount = %d, want 2", storage.SaveCount)
	}
	if storage.LoadCount != 1 {
		t.Errorf("LoadCount = %d, want 1", storage.LoadCount)
	}
	done := make(chan struct{})
	updateChan <- UpdateRequest{Flush: true, Done: done}
	<-done
	if storage.SaveCount != 2 {
		t.Errorf("SaveCount = %d, want 2", storage.SaveCount)
	}
	done = make(chan struct{})
	updateChan <- UpdateRequest{Flush: true, Done: done}
	<-done
	if storage.SaveCount != 2 {
		t.Errorf("SaveCount = %d, want 2", storage.SaveCount)
	}
}

type failingWriterFactory struct {
	writeErr      error
	closeErr      error
	ctxCanceledOn bool
}

func (f *failingWriterFactory) NewReader(ctx context.Context) (io.ReadCloser, error) {
	return nil, storage.ErrObjectNotExist
}

func (f *failingWriterFactory) NewWriter(ctx context.Context) io.WriteCloser {
	return &failingWriter{ctx: ctx, f: f}
}

type failingWriter struct {
	ctx context.Context
	f   *failingWriterFactory
}

func (w *failingWriter) Write(p []byte) (int, error) {
	if w.f.writeErr != nil {
		return 0, w.f.writeErr
	}
	return len(p), nil
}

func (w *failingWriter) Close() error {
	if w.ctx.Err() != nil {
		w.f.ctxCanceledOn = true
	}
	return w.f.closeErr
}

func TestStorageSaveReturnsWriterCloseError(t *testing.T) {
	boom := errors.New("gcs close failed")
	s := NewStorage(&failingWriterFactory{closeErr: boom})
	err := s.Save(logic.GameState{Current: 1})
	if !errors.Is(err, boom) {
		t.Fatalf("Save err = %v, want %v", err, boom)
	}
}

func TestStorageSaveCancelsContextOnWriteError(t *testing.T) {
	boom := errors.New("write error")
	f := &failingWriterFactory{writeErr: boom}
	s := NewStorage(f)
	// Write enough incompressible/board data or trigger gzip flush error on ww.Close().
	err := s.Save(logic.GameState{Current: 1})
	if !errors.Is(err, boom) {
		t.Fatalf("Save err = %v, want %v", err, boom)
	}
	if !f.ctxCanceledOn {
		t.Fatal("expected writer context to be canceled before Close on write error")
	}
}

func TestIsPreconditionFailed(t *testing.T) {
	if !isPreconditionFailed(&googleapi.Error{Code: http.StatusPreconditionFailed}) {
		t.Fatal("expected 412 to be treated as precondition failed")
	}
	if isPreconditionFailed(&googleapi.Error{Code: http.StatusInternalServerError}) {
		t.Fatal("expected 500 not to be treated as precondition failed")
	}
}

func TestDelayedStorageRecoversFromTransientLoadError(t *testing.T) {
	boom := errors.New("transient gcs error")
	underlying := &memoryStorage{loadErr: boom}
	delayed := NewDelayedStorage(context.Background(), underlying, make(chan UpdateRequest))
	defer func() { _ = delayed.Close() }()

	if _, err := delayed.Load(); !errors.Is(err, boom) {
		t.Fatalf("first Load err = %v, want %v", err, boom)
	}
	// Transient error clears; subsequent Load should succeed without poison.
	underlying.loadErr = nil
	underlying.saved = &logic.GameState{
		Current:  2,
		Revision: 5,
		Boards:   []*logic.Board{logic.NewBoardFromString("#####\n#O..#\n#####")},
	}
	loaded, err := delayed.Load()
	if err != nil {
		t.Fatalf("second Load err = %v, want nil", err)
	}
	if loaded.Current != 2 || loaded.Revision != 5 {
		t.Fatalf("loaded = %+v, want Current=2 Revision=5", loaded)
	}
}

func TestDelayedStorageRollsBackCacheOnSaveFailure(t *testing.T) {
	underlying := &memoryStorage{}
	updateChan := make(chan UpdateRequest)
	delayed := NewDelayedStorage(context.Background(), underlying, updateChan)
	defer func() { _ = delayed.Close() }()

	initial := logic.GameState{
		Current:  0,
		Revision: 1,
		Boards:   []*logic.Board{logic.NewBoardFromString("#####\n#O..#\n#####")},
	}
	if err := delayed.Save(initial); err != nil {
		t.Fatalf("initial Save: %v", err)
	}

	boom := errors.New("write failed")
	underlying.saveErr = boom
	failed := logic.GameState{
		Current:  0,
		Revision: 2,
		Boards:   []*logic.Board{logic.NewBoardFromString("#####\n#.O.#\n#####")},
	}
	if err := delayed.Save(failed); !errors.Is(err, boom) {
		t.Fatalf("failed Save err = %v, want %v", err, boom)
	}

	// Clear write error and trigger a periodic flush: the failed Save must NOT be flushed.
	underlying.saveErr = nil
	done := make(chan struct{})
	updateChan <- UpdateRequest{Flush: true, Done: done}
	<-done

	if underlying.saved.Revision != 1 {
		t.Fatalf("underlying revision = %d, want 1 (failed save leaked on flush)", underlying.saved.Revision)
	}
	loaded, err := delayed.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if loaded.Revision != 1 {
		t.Fatalf("cached revision = %d, want 1", loaded.Revision)
	}
}

func TestDelayedStorageReloadAndConflictInvalidatesCache(t *testing.T) {
	underlying := &memoryStorage{
		saved: &logic.GameState{
			Current:  0,
			Revision: 1,
			Boards:   []*logic.Board{logic.NewBoardFromString("#####\n#O..#\n#####")},
		},
	}
	delayed := NewDelayedStorage(context.Background(), underlying, make(chan UpdateRequest))
	defer func() { _ = delayed.Close() }()

	// Another instance advances underlying storage.
	underlying.saved = &logic.GameState{
		Current:  0,
		Revision: 3,
		Boards:   []*logic.Board{logic.NewBoardFromString("#####\n#..O#\n#####")},
	}
	// Reload bypasses stale cache.
	reloaded, err := delayed.Reload()
	if err != nil {
		t.Fatalf("Reload: %v", err)
	}
	if reloaded.Revision != 3 {
		t.Fatalf("reloaded revision = %d, want 3", reloaded.Revision)
	}

	// Conflict on Save invalidates cache so next Load fetches fresh state.
	underlying.saveErr = logic.ErrConflict
	if err := delayed.Save(logic.GameState{Current: 0, Revision: 4}); !errors.Is(err, logic.ErrConflict) {
		t.Fatalf("Save err = %v, want ErrConflict", err)
	}
	underlying.saveErr = nil
	underlying.saved.Revision = 5
	loaded, err := delayed.Load()
	if err != nil {
		t.Fatalf("Load after conflict: %v", err)
	}
	if loaded.Revision != 5 {
		t.Fatalf("loaded revision = %d, want 5", loaded.Revision)
	}
}

func TestDelayedStorageClosePreventsDeadlock(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	updateChan := NewUpdateChanContext(ctx, 5*time.Millisecond)
	delayed := NewDelayedStorage(ctx, &memoryStorage{}, updateChan)
	cancel()
	if err := delayed.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := delayed.Save(logic.GameState{}); !errors.Is(err, ErrStorageClosed) {
		t.Fatalf("Save after Close = %v, want ErrStorageClosed", err)
	}
	if _, err := delayed.Load(); !errors.Is(err, ErrStorageClosed) {
		t.Fatalf("Load after Close = %v, want ErrStorageClosed", err)
	}
}
