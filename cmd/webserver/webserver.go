package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	_ "net/http/pprof"
	"os"
	"path"
	"sync"
	"time"

	"cloud.google.com/go/storage"
	"github.com/jaeyeom/sokoban/logic"
	"github.com/jaeyeom/sokoban/storage/gcloud"
	"github.com/jaeyeom/sugo/errors/must"
)

var (
	dataPath = flag.String("data_path", "./data/", "Path to data directory")
)

type Server struct {
	mu            sync.Mutex
	games         map[string]*logic.Game
	storages      map[string]logic.Storage
	sessions      map[string]*gameSession
	createStorage func(string) logic.Storage
	levels        []byte
	index         []byte
	gameApp       []byte
}

// gameSession serializes move, undo, and save for one game.
type gameSession struct {
	mu      sync.Mutex
	game    *logic.Game
	storage logic.Storage
	loaded  bool
	ready   chan struct{}
}

func createStorage(gameID string) logic.Storage {
	bucket := os.Getenv("BUCKET")
	if bucket == "" {
		bucket = "sokoban-jaeyeom"
	}
	ctx := context.Background()
	client, err := storage.NewClient(ctx)
	if err != nil {
		log.Fatal(err)
	}
	storage := gcloud.NewStorage(gcloud.NewGCSObject(
		client, bucket, fmt.Sprintf("save-%s.json.gz", gameID)))
	delayedStorage := gcloud.NewDelayedStorage(
		context.Background(),
		storage,
		gcloud.NewUpdateChan(10*time.Second),
	)
	return delayedStorage
}

func (s *Server) sessionFor(gameID string) *gameSession {
	for {
		s.mu.Lock()
		if s.sessions == nil {
			s.sessions = make(map[string]*gameSession)
		}
		if sess, ok := s.sessions[gameID]; ok {
			s.mu.Unlock()
			<-sess.ready
			if sess.game != nil {
				return sess
			}
			continue
		}
		sess := &gameSession{ready: make(chan struct{})}
		s.sessions[gameID] = sess
		if s.games != nil {
			if game, ok := s.games[gameID]; ok {
				sess.game = game
				if s.storages != nil {
					sess.storage = s.storages[gameID]
				}
				sess.loaded = true
				close(sess.ready)
				s.mu.Unlock()
				return sess
			}
		}
		s.mu.Unlock()

		initialized := false
		defer func() {
			if !initialized {
				s.mu.Lock()
				if s.sessions[gameID] == sess {
					delete(s.sessions, gameID)
				}
				s.mu.Unlock()
				close(sess.ready)
			}
		}()

		st := s.createStorage(gameID)
		game := logic.NewGame(logic.NewBoardsFromString(string(s.levels)), st)

		s.mu.Lock()
		if s.games == nil {
			s.games = make(map[string]*logic.Game)
		}
		if s.storages == nil {
			s.storages = make(map[string]logic.Storage)
		}
		sess.game = game
		sess.storage = st
		s.games[gameID] = game
		s.storages[gameID] = st
		initialized = true
		close(sess.ready)
		s.mu.Unlock()
		return sess
	}
}

func (s *Server) loadIfNeeded(sess *gameSession) error {
	if sess.loaded {
		return nil
	}
	err := sess.game.Load()
	if err != nil && !errors.Is(err, logic.ErrNotFound) {
		return err
	}
	sess.loaded = true
	return nil
}

func (s *Server) reloadSession(sess *gameSession) error {
	err := sess.game.Reload()
	if err != nil && !errors.Is(err, logic.ErrNotFound) {
		return err
	}
	sess.loaded = true
	return nil
}

func applyAction(game *logic.Game, action string) (changed bool, ok bool) {
	switch action {
	case "right":
		return game.Move(logic.East), true
	case "left":
		return game.Move(logic.West), true
	case "up":
		return game.Move(logic.North), true
	case "down":
		return game.Move(logic.South), true
	case "undo":
		return game.UndoMove(), true
	case "reset":
		return game.ResetLevel(), true
	case "next":
		return game.AdvanceIfSolved(), true
	case "", ".":
		return false, true
	default:
		return false, false
	}
}

type gameResponse struct {
	Current int    `json:"current"`
	Grid    string `json:"grid"`
	Version int64  `json:"version"`
}

func writeGameJSON(w http.ResponseWriter, status int, resp gameResponse) {
	b, err := json.Marshal(resp)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if _, err := w.Write(b); err != nil {
		log.Printf("write game response: %v", err)
	}
}

const maxConflictRetries = 3

func (s *Server) handleGame(w http.ResponseWriter, r *http.Request) {
	gameID := r.URL.Path[len("/game/"):]
	sess := s.sessionFor(gameID)
	if r.Method == http.MethodGet {
		sess.mu.Lock()
		err := s.loadIfNeeded(sess)
		sess.mu.Unlock()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		if _, err := w.Write(s.index); err != nil {
			log.Printf("write index: %v", err)
		}
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Action  string `json:"action"`
		Version *int64 `json:"version,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	sess.mu.Lock()
	if err := s.loadIfNeeded(sess); err != nil {
		sess.mu.Unlock()
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	game := sess.game
	if req.Action == "" || req.Action == "." {
		// Refresh from backing storage when supported so cross-instance reads stay current.
		if _, isReloader := sess.storage.(logic.Reloader); isReloader {
			if err := s.reloadSession(sess); err != nil {
				sess.mu.Unlock()
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
		}
		resp := gameResponse{
			Current: game.CurrentLevel(),
			Grid:    game.CurrentBoard().String(),
			Version: game.Version(),
		}
		sess.mu.Unlock()
		writeGameJSON(w, http.StatusOK, resp)
		return
	}

	var resp gameResponse
	for attempt := 0; attempt < maxConflictRetries; attempt++ {
		if req.Version != nil && *req.Version != game.Version() {
			if _, isReloader := sess.storage.(logic.Reloader); isReloader {
				if err := s.reloadSession(sess); err != nil {
					sess.mu.Unlock()
					http.Error(w, err.Error(), http.StatusInternalServerError)
					return
				}
			}
			if *req.Version != game.Version() {
				resp = gameResponse{
					Current: game.CurrentLevel(),
					Grid:    game.CurrentBoard().String(),
					Version: game.Version(),
				}
				sess.mu.Unlock()
				writeGameJSON(w, http.StatusConflict, resp)
				return
			}
		}

		snap := game.Snapshot()
		changed, valid := applyAction(game, req.Action)
		if !valid {
			sess.mu.Unlock()
			http.Error(w, "invalid action", http.StatusBadRequest)
			return
		}
		if !changed {
			resp = gameResponse{
				Current: game.CurrentLevel(),
				Grid:    game.CurrentBoard().String(),
				Version: game.Version(),
			}
			sess.mu.Unlock()
			writeGameJSON(w, http.StatusOK, resp)
			return
		}

		err := game.Save()
		if err == nil {
			resp = gameResponse{
				Current: game.CurrentLevel(),
				Grid:    game.CurrentBoard().String(),
				Version: game.Version(),
			}
			sess.mu.Unlock()
			writeGameJSON(w, http.StatusOK, resp)
			return
		}
		game.Restore(snap)

		if errors.Is(err, logic.ErrConflict) {
			if reloadErr := s.reloadSession(sess); reloadErr != nil {
				sess.mu.Unlock()
				http.Error(w, reloadErr.Error(), http.StatusInternalServerError)
				return
			}
			continue
		}
		sess.mu.Unlock()
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	resp = gameResponse{
		Current: game.CurrentLevel(),
		Grid:    game.CurrentBoard().String(),
		Version: game.Version(),
	}
	sess.mu.Unlock()
	writeGameJSON(w, http.StatusConflict, resp)
}

func main() {
	flag.Parse()
	levels := must.Bytes(os.ReadFile(path.Join(*dataPath, "levels.txt")))
	tileset := must.Bytes(os.ReadFile(path.Join(*dataPath, "assets/tileset.png")))
	index := must.Bytes(os.ReadFile(path.Join(*dataPath, "index.html")))
	gameApp := must.Bytes(os.ReadFile(path.Join(*dataPath, "app/game.js")))
	bundle := must.Bytes(os.ReadFile(path.Join(*dataPath, "app/dist/bundle.js")))
	s := Server{
		games:         make(map[string]*logic.Game),
		storages:      make(map[string]logic.Storage),
		createStorage: createStorage,
		levels:        levels,
		index:         index,
		gameApp:       gameApp,
	}
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	// Start the web server.
	http.HandleFunc("/assets/tileset.png", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		w.Write(tileset)
	})
	http.HandleFunc("/app/game.js", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/javascript")
		w.Write(gameApp)
	})
	http.HandleFunc("/app/dist/bundle.js", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/javascript")
		w.Write(bundle)
	})
	http.HandleFunc("/game/", s.handleGame)
	if err := http.ListenAndServe(":"+port, nil); err != nil {
		log.Fatal(err)
	}
}
