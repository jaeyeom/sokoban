package logic

import (
	"encoding/json"
	"errors"
	"strings"
)

func NewBoardsFromString(strBoards string) []*Board {
	var boards []*Board
	lines := append(strings.Split(strings.TrimSpace(strBoards), "\n"), "")
	start := 0
	for i, line := range lines {
		if strings.TrimSpace(line) == "" {
			if start == i {
				// Skip the empty board.
				start = i + 1
				continue
			}
			boards = append(boards, NewBoardFromStringLines(lines[start:i]))
			start = i + 1
		}
	}
	return boards
}

// GameState represents the state of a game.
type GameState struct {
	Current  int      `json:"current"`
	Boards   []*Board `json:"boards,omitempty"`
	Revision int64    `json:"revision,omitempty"`
}

// InMemoryStorage represents an in-memory storage.
type InMemoryStorage struct {
	Stored []byte
}

// Save saves the game state.
func (ims *InMemoryStorage) Save(gs GameState) error {
	b, err := json.Marshal(&gs)
	if err != nil {
		return err
	}
	ims.Stored = b
	return nil
}

// Load loads the game state.
func (ims *InMemoryStorage) Load() (GameState, error) {
	var gs GameState
	err := json.Unmarshal(ims.Stored, &gs)
	return gs, err
}

// Storage represents a storage.
type Storage interface {
	Save(gs GameState) error
	Load() (GameState, error)
}

// Reloader is an optional interface implemented by Storage backends that can
// bypass caches to fetch the latest persisted state.
type Reloader interface {
	Reload() (GameState, error)
}

// GameSnapshot captures the current board, level index, and revision so a
// single-action mutation can be rolled back if persistence fails.
type GameSnapshot struct {
	current  int
	revision int64
	board    *Board
}

// Game represents a game with multiple boards.
type Game struct {
	current  int
	boards   []*Board
	storage  Storage
	revision int64
}

// NewGame returns a new game with the given boards.
func NewGame(boards []*Board, storage Storage) *Game {
	if storage == nil {
		storage = &InMemoryStorage{}
	}
	return &Game{current: 0, boards: boards, storage: storage}
}

// Version returns the monotonic revision counter for this game.
func (g *Game) Version() int64 {
	return g.revision
}

// Snapshot captures the current board and level index before an action.
func (g *Game) Snapshot() GameSnapshot {
	snap := GameSnapshot{
		current:  g.current,
		revision: g.revision,
	}
	if g.current >= 0 && g.current < len(g.boards) && g.boards[g.current] != nil {
		snap.board = g.boards[g.current].Clone()
	}
	return snap
}

// Restore rolls back a single-action mutation captured by Snapshot.
func (g *Game) Restore(snap GameSnapshot) {
	g.current = snap.current
	g.revision = snap.revision
	if snap.board != nil && snap.current >= 0 && snap.current < len(g.boards) {
		g.boards[snap.current] = snap.board
	}
}

// CurrentLevel returns the current level number.
func (g *Game) CurrentLevel() int {
	return g.current + 1
}

// CurrentBoard returns the current board.
func (g *Game) CurrentBoard() *Board {
	return g.boards[g.current]
}

// NextBoard moves to the next board.
func (g *Game) NextBoard() {
	if len(g.boards) == 0 {
		return
	}
	g.current = (g.current + 1) % len(g.boards)
	g.revision++
}

// AdvanceIfSolved moves to the next board if the current board is solved.
// It returns true if the level changed.
func (g *Game) AdvanceIfSolved() bool {
	if len(g.boards) == 0 || !g.CurrentBoard().IsSolved() {
		return false
	}
	g.NextBoard()
	return true
}

// PrevBoard moves to the previous board.
func (g *Game) PrevBoard() {
	if len(g.boards) == 0 {
		return
	}
	g.current = (g.current - 1 + len(g.boards)) % len(g.boards)
	g.revision++
}

// Move moves the player in dir and returns true if the board changed.
func (g *Game) Move(dir Vec2D) bool {
	if len(g.boards) == 0 {
		return false
	}
	if g.CurrentBoard().MovePlayer(dir) == PlayerMoveFailed {
		return false
	}
	g.revision++
	return true
}

// Left moves the player to the left.
func (g *Game) Left() {
	g.Move(West)
}

// Right moves the player to the right.
func (g *Game) Right() {
	g.Move(East)
}

// Up moves the player up.
func (g *Game) Up() {
	g.Move(North)
}

// Down moves the player down.
func (g *Game) Down() {
	g.Move(South)
}

// UndoMove undoes the last player move and returns true if the board changed.
func (g *Game) UndoMove() bool {
	if len(g.boards) == 0 {
		return false
	}
	if g.CurrentBoard().UndoPlayerMove() == (PlayerMove{}) {
		return false
	}
	g.revision++
	return true
}

// Undo undoes the last player move.
func (g *Game) Undo() {
	g.UndoMove()
}

// ResetLevel resets the current level and returns true if any moves were undone.
func (g *Game) ResetLevel() bool {
	if len(g.boards) == 0 || g.CurrentBoard().MoveCount() == 0 {
		return false
	}
	g.CurrentBoard().Reset()
	g.revision++
	return true
}

// ResetCurrentLevel resets the current level.
func (g *Game) ResetCurrentLevel() {
	g.ResetLevel()
}

// Save saves the game.
func (g *Game) Save() error {
	return g.storage.Save(GameState{
		Current:  g.current,
		Boards:   g.boards,
		Revision: g.revision,
	})
}

var (
	ErrInvalidGameState = errors.New("invalid game state")

	// ErrNotFound is returned when a game has no saved object.
	ErrNotFound = errors.New("game not found")

	// ErrConflict is returned when a save loses an optimistic concurrency check.
	ErrConflict = errors.New("game state conflict")
)

func (g *Game) applyLoaded(loaded GameState) error {
	if loaded.Current < 0 || loaded.Current >= len(loaded.Boards) {
		return ErrInvalidGameState
	}
	g.current = loaded.Current
	g.boards = loaded.Boards
	g.revision = loaded.Revision
	return nil
}

// Load loads the game.
func (g *Game) Load() error {
	loaded, err := g.storage.Load()
	if err != nil {
		return err
	}
	return g.applyLoaded(loaded)
}

// Reload loads the latest persisted game state, bypassing storage caches when
// supported.
func (g *Game) Reload() error {
	var (
		loaded GameState
		err    error
	)
	if r, ok := g.storage.(Reloader); ok {
		loaded, err = r.Reload()
	} else {
		loaded, err = g.storage.Load()
	}
	if err != nil {
		return err
	}
	return g.applyLoaded(loaded)
}
