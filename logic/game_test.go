package logic

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestGameStateOmitsEmptyBoards(t *testing.T) {
	b, err := json.Marshal(GameState{Current: 2})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "boards") {
		t.Fatalf("empty boards were emitted: %s", b)
	}
}

func TestUndoWinningMoveStaysOnSolvedBoard(t *testing.T) {
	game := NewGame(NewBoardsFromString(`
		#####
		#OX+#
		#####

		#####
		#@X.#
		#...#
		#####`), &InMemoryStorage{})
	next := game.boards[1].String()
	game.boards[1].MovePlayer(East)
	dirtied := game.boards[1].String()
	if dirtied == next {
		t.Fatal("expected the next board to change")
	}

	game.Right()
	if game.CurrentLevel() != 1 {
		t.Fatalf("level = %d, want 1", game.CurrentLevel())
	}
	if !game.CurrentBoard().IsSolved() {
		t.Fatalf("board is not solved:\n%s", game.CurrentBoard())
	}
	if got := game.boards[1].String(); got != dirtied {
		t.Fatalf("next board was reset\ngot:\n%swant:\n%s", got, dirtied)
	}

	game.Undo()
	if game.CurrentLevel() != 1 {
		t.Fatalf("level after undo = %d, want 1", game.CurrentLevel())
	}
	if game.CurrentBoard().IsSolved() {
		t.Fatal("undo left the winning push in place")
	}
	want := NewBoardFromString(`
		#####
		#OX+#
		#####`).String()
	if got := game.CurrentBoard().String(); got != want {
		t.Fatalf("after undo\n%swant\n%s", got, want)
	}
	if got := game.boards[1].String(); got != dirtied {
		t.Fatalf("undo reset the next board\ngot:\n%swant:\n%s", got, dirtied)
	}
}

func ExampleNewBoardsFromString() {
	strBoards := `
		#####
		#OX+#
		#####

		#####
		#@X.#
		#...#
		#####`
	boards := NewBoardsFromString(strBoards)
	for i, board := range boards {
		fmt.Println("Board", i+1)
		fmt.Println(board)
	}
	// Output:
	// Board 1
	// #####
	// #OX+#
	// #####
	//
	// Board 2
	// #####
	// #@X.#
	// #...#
	// #####
}

func ExampleGame() {
	strBoards := `
		#####
		#OX+#
		#####

		#####
		#@X.#
		#...#
		#####`
	boards := NewBoardsFromString(strBoards)
	var storage InMemoryStorage
	game := NewGame(boards, &storage)
	printCurrent := func() {
		fmt.Println("Level", game.CurrentLevel())
		fmt.Println(game.CurrentBoard())
	}
	sequence := func(funcs ...func()) {
		for _, f := range funcs {
			f()
			printCurrent()
		}
	}
	save := func() {
		if err := game.Save(); err != nil {
			panic(err)
		}
	}
	load := func() {
		if err := game.Load(); err != nil {
			panic(err)
		}
	}
	printCurrent()
	sequence(
		game.Right,
		game.Undo,
		game.Right,
		game.NextBoard,
		game.Right,
		game.Right,
		game.Undo,
		game.Down,
		game.Right,
		save,
		game.Right,
		game.Up,
		game.Left,
		load,
		game.ResetCurrentLevel,
	)
	// Output:
	// Level 1
	// #####
	// #OX+#
	// #####
	//
	// Level 1
	// #####
	// #.O*#
	// #####
	//
	// Level 1
	// #####
	// #OX+#
	// #####
	//
	// Level 1
	// #####
	// #.O*#
	// #####
	//
	// Level 2
	// #####
	// #@X.#
	// #...#
	// #####
	//
	// Level 2
	// #####
	// #+OX#
	// #...#
	// #####
	//
	// Level 2
	// #####
	// #+OX#
	// #...#
	// #####
	//
	// Level 2
	// #####
	// #@X.#
	// #...#
	// #####
	//
	// Level 2
	// #####
	// #+X.#
	// #O..#
	// #####
	//
	// Level 2
	// #####
	// #+X.#
	// #.O.#
	// #####
	//
	// Level 2
	// #####
	// #+X.#
	// #.O.#
	// #####
	//
	// Level 2
	// #####
	// #+X.#
	// #..O#
	// #####
	//
	// Level 2
	// #####
	// #+XO#
	// #...#
	// #####
	//
	// Level 2
	// #####
	// #*O.#
	// #...#
	// #####
	//
	// Level 2
	// #####
	// #+X.#
	// #.O.#
	// #####
	//
	// Level 2
	// #####
	// #@X.#
	// #...#
	// #####
}

func TestGameLoadRejectsNegativeCurrent(t *testing.T) {
	storage := &InMemoryStorage{}
	if err := storage.Save(GameState{
		Current: -1,
		Boards:  NewBoardsFromString("#####\n#O..#\n#####"),
	}); err != nil {
		t.Fatal(err)
	}
	game := NewGame(NewBoardsFromString("#####\n#O..#\n#####"), storage)
	if err := game.Load(); !errors.Is(err, ErrInvalidGameState) {
		t.Fatalf("Load err = %v, want ErrInvalidGameState", err)
	}
}

func TestGameSnapshotRestoreAndRevision(t *testing.T) {
	game := NewGame(NewBoardsFromString("#####\n#OX+#\n#####\n\n#####\n#O..#\n#####"), &InMemoryStorage{})
	if game.Version() != 0 {
		t.Fatalf("initial version = %d, want 0", game.Version())
	}
	// Blocked move does not change revision.
	if game.Move(West) {
		t.Fatal("Move(West) into wall returned true")
	}
	if game.Version() != 0 {
		t.Fatalf("version after blocked move = %d, want 0", game.Version())
	}

	snap := game.Snapshot()
	if !game.Move(East) {
		t.Fatal("Move(East) returned false")
	}
	if game.Version() != 1 {
		t.Fatalf("version after move = %d, want 1", game.Version())
	}
	game.Restore(snap)
	if game.Version() != 0 {
		t.Fatalf("version after restore = %d, want 0", game.Version())
	}
	if game.CurrentBoard().MoveCount() != 0 {
		t.Fatalf("move count after restore = %d, want 0", game.CurrentBoard().MoveCount())
	}
	want := NewBoardFromString("#####\n#OX+#\n#####").String()
	if got := game.CurrentBoard().String(); got != want {
		t.Fatalf("board after restore:\n%swant:\n%s", got, want)
	}
}
