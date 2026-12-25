package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/jaeyeom/sokoban/logic"
)

func postGame(s *Server, id, body string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/game/"+id, strings.NewReader(body))
	s.handleGame(w, req)
	return w
}

func TestNextLevelAfterSolve(t *testing.T) {
	levels := []byte(`
#####
#OX+#
#####

#####
#@X.#
#...#
#####
`)
	var storage logic.InMemoryStorage
	s := &Server{
		games: map[string]*logic.Game{
			"1": logic.NewGame(logic.NewBoardsFromString(string(levels)), &storage),
		},
		storages: map[string]logic.Storage{"1": &storage},
	}
	stayed := postGame(s, "1", `{"action":"next"}`)
	if stayed.Code != http.StatusOK {
		t.Fatalf("unsolved next status = %d", stayed.Code)
	}
	if s.games["1"].CurrentLevel() != 1 {
		t.Fatalf("unsolved next level = %d, want 1", s.games["1"].CurrentLevel())
	}

	solved := postGame(s, "1", `{"action":"right"}`)
	if solved.Code != http.StatusOK {
		t.Fatalf("solve status = %d body %s", solved.Code, solved.Body.String())
	}
	if s.games["1"].CurrentLevel() != 1 {
		t.Fatalf("solved level = %d, want 1", s.games["1"].CurrentLevel())
	}
	if !strings.Contains(solved.Body.String(), "#.O*#") {
		t.Fatalf("solved grid = %s", solved.Body.String())
	}

	advanced := postGame(s, "1", `{"action":"next"}`)
	if advanced.Code != http.StatusOK {
		t.Fatalf("next status = %d body %s", advanced.Code, advanced.Body.String())
	}
	if s.games["1"].CurrentLevel() != 2 {
		t.Fatalf("level = %d, want 2", s.games["1"].CurrentLevel())
	}
	if !strings.Contains(advanced.Body.String(), "#@X.#") {
		t.Fatalf("next grid = %s", advanced.Body.String())
	}
}

type loadErrStorage struct {
	err error
}

func (s loadErrStorage) Save(gs logic.GameState) error { return nil }

func (s loadErrStorage) Load() (logic.GameState, error) {
	return logic.GameState{}, s.err
}

func TestLoadErrorIsReturned(t *testing.T) {
	loads := 0
	s := &Server{
		games:    map[string]*logic.Game{},
		storages: map[string]logic.Storage{},
		createStorage: func(string) logic.Storage {
			return loadCountStorage{loads: &loads, err: errors.New("gcs down")}
		},
		levels: []byte("#####\n#O..#\n#####\n"),
	}
	first := postGame(s, "missing", `{"action":"right"}`)
	if first.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500; body %s", first.Code, first.Body.String())
	}
	second := postGame(s, "missing", `{"action":"right"}`)
	if second.Code != http.StatusInternalServerError {
		t.Fatalf("retry status = %d, want 500; body %s", second.Code, second.Body.String())
	}
	if loads != 2 {
		t.Fatalf("loads = %d, want 2", loads)
	}
}

type loadCountStorage struct {
	loads *int
	err   error
}

func (s loadCountStorage) Save(gs logic.GameState) error { return nil }

func (s loadCountStorage) Load() (logic.GameState, error) {
	*s.loads++
	return logic.GameState{}, s.err
}

func TestMissingSaveStartsNewGame(t *testing.T) {
	s := &Server{
		games:    map[string]*logic.Game{},
		storages: map[string]logic.Storage{},
		createStorage: func(string) logic.Storage {
			return loadErrStorage{err: logic.ErrNotFound}
		},
		levels: []byte("#####\n#O..#\n#####\n"),
	}
	w := postGame(s, "new", `{"action":"right"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d body %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "#.O.#") {
		t.Fatalf("grid = %s", w.Body.String())
	}
	if s.games["new"].CurrentLevel() != 1 {
		t.Fatalf("level = %d", s.games["new"].CurrentLevel())
	}
}

func TestOverlappingMoveAndUndo(t *testing.T) {
	const layout = "#####\n#O..#\n#####\n"
	var storage logic.InMemoryStorage
	game := logic.NewGame(logic.NewBoardsFromString(layout), &storage)
	s := &Server{
		games:    map[string]*logic.Game{"g": game},
		storages: map[string]logic.Storage{"g": &storage},
	}
	start := logic.NewBoardFromString(layout).String()
	movedBoard := logic.NewBoardFromString(layout)
	movedBoard.MovePlayer(logic.East)
	moved := movedBoard.String()

	var wg sync.WaitGroup
	release := make(chan struct{})
	for _, action := range []string{`{"action":"right"}`, `{"action":"undo"}`} {
		wg.Add(1)
		go func(action string) {
			defer wg.Done()
			<-release
			w := postGame(s, "g", action)
			if w.Code != http.StatusOK {
				t.Errorf("status = %d body %s", w.Code, w.Body.String())
			}
		}(action)
	}
	close(release)
	wg.Wait()

	got := s.games["g"].CurrentBoard().String()
	if got != start && got != moved {
		t.Fatalf("board\n%swant either\n%s\nor\n%s", got, start, moved)
	}
}

func Test_handleGame(t *testing.T) {
	tcs := []struct {
		method               string
		body                 string
		expectedCurrentBoard string
	}{
		{"GET", "", `
#####
#.O.#
#.XX#
#...#
#*++#
#####
`},
		{"POST", `{"action":"right"}`, `
#####
#..O#
#.XX#
#...#
#*++#
#####
`},
		{"POST", `{"action":"down"}`, `
#####
#...#
#.XO#
#..X#
#*++#
#####
`},
		{"POST", `{"action":"left"}`, `
#####
#...#
#XO.#
#..X#
#*++#
#####
`},
		{"POST", `{"action":"up"}`, `
#####
#.O.#
#X..#
#..X#
#*++#
#####
`},
		{"POST", `{"action":"undo"}`, `
#####
#...#
#XO.#
#..X#
#*++#
#####
`},
		{"POST", `{"action":"undo"}`, `
#####
#...#
#.XO#
#..X#
#*++#
#####
`},
	}
	b, err := os.ReadFile("../../data/levels.txt")
	if err != nil {
		log.Fatal(err)
	}
	var storage logic.InMemoryStorage
	s := Server{
		games: map[string]*logic.Game{
			"1": logic.NewGame(logic.NewBoardsFromString(string(b)), &storage),
		},
		storages: map[string]logic.Storage{
			"1": &storage,
		},
	}
	if err := s.games["1"].Save(); err != nil {
		t.Fatal(err)
	}
	for i, tc := range tcs {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(tc.method, "/game/1", strings.NewReader(tc.body))
		s.handleGame(w, req)
		expected := strings.TrimSpace(tc.expectedCurrentBoard) + "\n"
		if got := s.games["1"].CurrentBoard().String(); got != expected {
			t.Errorf("%d. CurrentBoard() = %q; want %q", i, got, expected)
		}
	}
}

type failingSaveStorage struct {
	mu      sync.Mutex
	saveErr error
	saves   int
	inner   logic.InMemoryStorage
}

func (f *failingSaveStorage) Save(gs logic.GameState) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.saves++
	if f.saveErr != nil {
		return f.saveErr
	}
	return f.inner.Save(gs)
}

func (f *failingSaveStorage) Load() (logic.GameState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.inner.Stored) == 0 {
		return logic.GameState{}, logic.ErrNotFound
	}
	return f.inner.Load()
}

func TestSaveFailureRollsBackInMemoryState(t *testing.T) {
	const layout = "#####\n#O..#\n#####\n"
	st := &failingSaveStorage{}
	game := logic.NewGame(logic.NewBoardsFromString(layout), st)
	s := &Server{
		games:    map[string]*logic.Game{"g": game},
		storages: map[string]logic.Storage{"g": st},
	}

	// First move succeeds.
	if w := postGame(s, "g", `{"action":"right"}`); w.Code != http.StatusOK {
		t.Fatalf("first right status = %d body %s", w.Code, w.Body.String())
	}
	afterFirst := game.CurrentBoard().String()

	// Next move fails on Save: in-memory state must roll back.
	st.saveErr = errors.New("gcs write failed")
	if w := postGame(s, "g", `{"action":"right"}`); w.Code != http.StatusInternalServerError {
		t.Fatalf("failed save status = %d, want 500", w.Code)
	}
	if got := game.CurrentBoard().String(); got != afterFirst {
		t.Fatalf("board mutated despite failed save:\n%swant:\n%s", got, afterFirst)
	}
	if game.Version() != 1 {
		t.Fatalf("version = %d, want 1", game.Version())
	}

	// Undo fails on Save: in-memory state must also roll back.
	if w := postGame(s, "g", `{"action":"undo"}`); w.Code != http.StatusInternalServerError {
		t.Fatalf("failed undo status = %d, want 500", w.Code)
	}
	if got := game.CurrentBoard().String(); got != afterFirst {
		t.Fatalf("undo mutated board despite failed save:\n%swant:\n%s", got, afterFirst)
	}

	// Once storage recovers, retrying undo succeeds once and returns to start.
	st.saveErr = nil
	if w := postGame(s, "g", `{"action":"undo"}`); w.Code != http.StatusOK {
		t.Fatalf("retry undo status = %d body %s", w.Code, w.Body.String())
	}
	if got := game.CurrentBoard().String(); got != layout {
		t.Fatalf("board after retry undo:\n%swant:\n%s", got, layout)
	}
}

func TestNoOpActionsSkipSave(t *testing.T) {
	const layout = "#####\n#OX+#\n#####\n"
	st := &failingSaveStorage{}
	game := logic.NewGame(logic.NewBoardsFromString(layout), st)
	s := &Server{
		games:    map[string]*logic.Game{"g": game},
		storages: map[string]logic.Storage{"g": st},
	}

	for _, body := range []string{
		`{"action":"."}`,
		`{"action":""}`,
		`{"action":"left"}`,  // wall
		`{"action":"undo"}`,  // empty history
		`{"action":"reset"}`, // no moves
		`{"action":"next"}`,  // unsolved
	} {
		w := postGame(s, "g", body)
		if w.Code != http.StatusOK {
			t.Fatalf("%s status = %d body %s", body, w.Code, w.Body.String())
		}
	}
	if st.saves != 0 {
		t.Fatalf("saves = %d, want 0 for no-op actions", st.saves)
	}
}

// sharedCASStore simulates a GCS object with generation checks shared by multiple instances.
type sharedCASStore struct {
	mu   sync.Mutex
	gen  int64
	data []byte
}

type instanceStorage struct {
	shared *sharedCASStore
	mu     sync.Mutex
	hasGen bool
	gen    int64
}

func (is *instanceStorage) Load() (logic.GameState, error) {
	return is.Reload()
}

func (is *instanceStorage) Reload() (logic.GameState, error) {
	is.shared.mu.Lock()
	data := append([]byte(nil), is.shared.data...)
	gen := is.shared.gen
	is.shared.mu.Unlock()

	is.mu.Lock()
	is.hasGen = true
	is.gen = gen
	is.mu.Unlock()

	if len(data) == 0 {
		return logic.GameState{}, logic.ErrNotFound
	}
	var gs logic.GameState
	if err := json.Unmarshal(data, &gs); err != nil {
		return logic.GameState{}, err
	}
	return gs, nil
}

func (is *instanceStorage) Save(gs logic.GameState) error {
	b, err := json.Marshal(&gs)
	if err != nil {
		return err
	}
	is.mu.Lock()
	hasGen := is.hasGen
	wantGen := is.gen
	is.mu.Unlock()

	is.shared.mu.Lock()
	defer is.shared.mu.Unlock()
	if hasGen && is.shared.gen != wantGen {
		return logic.ErrConflict
	}
	is.shared.gen++
	is.shared.data = b
	newGen := is.shared.gen

	is.mu.Lock()
	is.hasGen = true
	is.gen = newGen
	is.mu.Unlock()
	return nil
}

func TestMultiInstanceUndoReloadsOnConflict(t *testing.T) {
	const layout = "#####\n#O..#\n#...#\n#####\n"
	shared := &sharedCASStore{}
	newServer := func() *Server {
		return &Server{
			createStorage: func(string) logic.Storage {
				return &instanceStorage{shared: shared}
			},
			levels: []byte(layout),
		}
	}
	instA := newServer()
	instB := newServer()

	// Move 1 (right) hits Instance A.
	w1 := postGame(instA, "g", `{"action":"right"}`)
	if w1.Code != http.StatusOK {
		t.Fatalf("move 1 status = %d body %s", w1.Code, w1.Body.String())
	}
	var r1 gameResponse
	if err := json.Unmarshal(w1.Body.Bytes(), &r1); err != nil {
		t.Fatal(err)
	}

	// Move 2 (down) hits Instance B.
	w2 := postGame(instB, "g", fmt.Sprintf(`{"action":"down","version":%d}`, r1.Version))
	if w2.Code != http.StatusOK {
		t.Fatalf("move 2 status = %d body %s", w2.Code, w2.Body.String())
	}
	var r2 gameResponse
	if err := json.Unmarshal(w2.Body.Bytes(), &r2); err != nil {
		t.Fatal(err)
	}

	// Move 3 (undo) hits Instance A (whose cache only knew about move 1).
	// Even without version, CAS conflict forces A to reload and undo move 2 (down),
	// leaving the player at the position after move 1 (right).
	w3 := postGame(instA, "g", `{"action":"undo"}`)
	if w3.Code != http.StatusOK {
		t.Fatalf("undo status = %d body %s", w3.Code, w3.Body.String())
	}
	var r3 gameResponse
	if err := json.Unmarshal(w3.Body.Bytes(), &r3); err != nil {
		t.Fatal(err)
	}
	if r3.Grid != r1.Grid {
		t.Fatalf("after cross-instance undo:\n%swant position after move 1:\n%s", r3.Grid, r1.Grid)
	}
	if r3.Version != r2.Version+1 {
		t.Fatalf("version = %d, want %d", r3.Version, r2.Version+1)
	}
}

func TestStaleVersionReturnsConflictWithLatestState(t *testing.T) {
	const layout = "#####\n#O..#\n#####\n"
	shared := &sharedCASStore{}
	s := &Server{
		createStorage: func(string) logic.Storage {
			return &instanceStorage{shared: shared}
		},
		levels: []byte(layout),
	}

	// Tab 2 moves right (version 0 -> 1).
	w1 := postGame(s, "g", `{"action":"right","version":0}`)
	if w1.Code != http.StatusOK {
		t.Fatalf("tab 2 move status = %d body %s", w1.Code, w1.Body.String())
	}
	var r1 gameResponse
	if err := json.Unmarshal(w1.Body.Bytes(), &r1); err != nil {
		t.Fatal(err)
	}

	// Tab 1 (still at version 0) tries to undo; must get 409 and NOT undo Tab 2's move.
	w2 := postGame(s, "g", `{"action":"undo","version":0}`)
	if w2.Code != http.StatusConflict {
		t.Fatalf("stale tab status = %d, want 409; body %s", w2.Code, w2.Body.String())
	}
	var r2 gameResponse
	if err := json.Unmarshal(w2.Body.Bytes(), &r2); err != nil {
		t.Fatal(err)
	}
	if r2.Version != 1 || r2.Grid != r1.Grid {
		t.Fatalf("conflict response = %+v, want version 1 and grid %q", r2, r1.Grid)
	}
}

func TestMethodAndGameIDValidation(t *testing.T) {
	created := 0
	s := &Server{
		createStorage: func(string) logic.Storage {
			created++
			return &logic.InMemoryStorage{}
		},
		levels: []byte("#####\n#O..#\n#####\n"),
	}

	for _, method := range []string{http.MethodPut, http.MethodDelete, http.MethodHead} {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(method, "/game/valid-id", nil)
		s.handleGame(w, req)
		if w.Code != http.StatusMethodNotAllowed {
			t.Fatalf("method %s status = %d, want 405", method, w.Code)
		}
	}

	for _, id := range []string{"", "../secret", "a/b", "bad%20id", strings.Repeat("a", maxGameIDLength+1)} {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/game/"+id, strings.NewReader(`{"action":"."}`))
		s.handleGame(w, req)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("gameID %q status = %d, want 400", id, w.Code)
		}
	}

	if created != 0 {
		t.Fatalf("createStorage called %d times for invalid requests, want 0", created)
	}
}

func TestRequestBodySizeLimit(t *testing.T) {
	s := &Server{
		createStorage: func(string) logic.Storage {
			return loadErrStorage{err: logic.ErrNotFound}
		},
		levels: []byte("#####\n#O..#\n#####\n"),
	}
	huge := `{"action":"` + strings.Repeat("a", maxActionBodyBytes+100) + `"}`
	w := postGame(s, "g", huge)
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("huge body status = %d, want 413", w.Code)
	}
}

func TestRoutesDoNotExposePprof(t *testing.T) {
	s := &Server{}
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/debug/pprof/", nil)
	s.routes().ServeHTTP(w, req)
	if w.Code != http.StatusNotFound {
		t.Fatalf("/debug/pprof/ status = %d, want 404", w.Code)
	}
}

type closableStubStorage struct {
	closed bool
}

func (c *closableStubStorage) Save(gs logic.GameState) error { return nil }
func (c *closableStubStorage) Load() (logic.GameState, error) {
	return logic.GameState{}, logic.ErrNotFound
}
func (c *closableStubStorage) Close() error {
	c.closed = true
	return nil
}

func TestSessionEvictionAndClose(t *testing.T) {
	var created []*closableStubStorage
	s := &Server{
		maxSessions: 2,
		createStorage: func(string) logic.Storage {
			st := &closableStubStorage{}
			created = append(created, st)
			return st
		},
		levels: []byte("#####\n#O..#\n#####\n"),
	}

	for _, id := range []string{"g1", "g2", "g3"} {
		w := postGame(s, id, `{"action":"."}`)
		if w.Code != http.StatusOK {
			t.Fatalf("%s status = %d", id, w.Code)
		}
	}
	if !created[0].closed {
		t.Fatal("expected oldest idle session g1 storage to be closed on eviction")
	}
	if created[1].closed || created[2].closed {
		t.Fatal("expected recent sessions g2 and g3 to remain open")
	}
	s.Close()
	if !created[1].closed || !created[2].closed {
		t.Fatal("expected Close() to close remaining sessions")
	}
}
