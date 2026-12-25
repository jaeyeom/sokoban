package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path"
	"sync"
	"syscall"
	"time"

	"cloud.google.com/go/storage"
	"github.com/jaeyeom/sokoban/logic"
	"github.com/jaeyeom/sokoban/storage/gcloud"
	"github.com/jaeyeom/sugo/errors/must"
)

const (
	maxConflictRetries = 3
	maxActionBodyBytes = 4096
	maxGameIDLength    = 128
	defaultMaxSessions = 1024
	defaultSessionTTL  = 30 * time.Minute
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
	maxSessions   int
	sessionTTL    time.Duration
	levels        []byte
	tileset       []byte
	index         []byte
	gameApp       []byte
	bundle        []byte
}

// gameSession serializes move, undo, and save for one game.
type gameSession struct {
	mu         sync.Mutex
	game       *logic.Game
	storage    logic.Storage
	loaded     bool
	ready      chan struct{}
	active     int
	lastAccess time.Time
}

func (sess *gameSession) closeStorage() {
	if c, ok := sess.storage.(io.Closer); ok {
		if err := c.Close(); err != nil {
			log.Printf("close storage: %v", err)
		}
	}
}

func isValidGameID(id string) bool {
	if len(id) == 0 || len(id) > maxGameIDLength {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		isAlpha := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
		isDigit := c >= '0' && c <= '9'
		if !isAlpha && !isDigit && c != '-' && c != '_' {
			return false
		}
	}
	return true
}

func newGCSStorageFactory(client *storage.Client, bucket string) func(string) logic.Storage {
	return func(gameID string) logic.Storage {
		ctx, cancel := context.WithCancel(context.Background())
		st := gcloud.NewStorage(gcloud.NewGCSObject(
			client, bucket, fmt.Sprintf("save-%s.json.gz", gameID)))
		ds := gcloud.NewDelayedStorage(
			ctx,
			st,
			gcloud.NewUpdateChanContext(ctx, 10*time.Second),
		)
		return &closableStorage{DelayedStorage: ds, cancel: cancel}
	}
}

type closableStorage struct {
	*gcloud.DelayedStorage
	cancel context.CancelFunc
}

func (c *closableStorage) Close() error {
	c.cancel()
	return c.DelayedStorage.Close()
}

func (s *Server) sessionLimits() (int, time.Duration) {
	maxSess := s.maxSessions
	if maxSess <= 0 {
		maxSess = defaultMaxSessions
	}
	ttl := s.sessionTTL
	if ttl <= 0 {
		ttl = defaultSessionTTL
	}
	return maxSess, ttl
}

// evictLocked removes idle sessions past TTL or over capacity while holding s.mu,
// returning removed sessions so the caller can close them after releasing s.mu.
func (s *Server) evictLocked(now time.Time) []*gameSession {
	maxSess, ttl := s.sessionLimits()
	var evicted []*gameSession
	for id, sess := range s.sessions {
		if sess.active == 0 && !sess.lastAccess.IsZero() && now.Sub(sess.lastAccess) > ttl {
			delete(s.sessions, id)
			delete(s.games, id)
			delete(s.storages, id)
			evicted = append(evicted, sess)
		}
	}
	for len(s.sessions) > maxSess {
		var (
			oldestID   string
			oldestSess *gameSession
		)
		for id, sess := range s.sessions {
			if sess.active > 0 {
				continue
			}
			if oldestSess == nil || sess.lastAccess.Before(oldestSess.lastAccess) {
				oldestID = id
				oldestSess = sess
			}
		}
		if oldestSess == nil {
			break
		}
		delete(s.sessions, oldestID)
		delete(s.games, oldestID)
		delete(s.storages, oldestID)
		evicted = append(evicted, oldestSess)
	}
	return evicted
}

// Close closes all cached session storages.
func (s *Server) Close() {
	s.mu.Lock()
	evicted := make([]*gameSession, 0, len(s.sessions))
	for id, sess := range s.sessions {
		evicted = append(evicted, sess)
		delete(s.sessions, id)
		delete(s.games, id)
		delete(s.storages, id)
	}
	s.mu.Unlock()
	for _, sess := range evicted {
		<-sess.ready
		sess.closeStorage()
	}
}

func (s *Server) sessionFor(gameID string) (*gameSession, func()) {
	for {
		now := time.Now()
		s.mu.Lock()
		if s.sessions == nil {
			s.sessions = make(map[string]*gameSession)
		}
		if sess, ok := s.sessions[gameID]; ok {
			sess.active++
			sess.lastAccess = now
			s.mu.Unlock()
			<-sess.ready
			if sess.game != nil {
				return sess, s.releaseFunc(sess)
			}
			s.releaseFunc(sess)()
			continue
		}
		sess := &gameSession{
			ready:      make(chan struct{}),
			active:     1,
			lastAccess: now,
		}
		s.sessions[gameID] = sess
		if s.games != nil {
			if game, ok := s.games[gameID]; ok {
				sess.game = game
				if s.storages != nil {
					sess.storage = s.storages[gameID]
				}
				sess.loaded = true
				close(sess.ready)
				evicted := s.evictLocked(now)
				s.mu.Unlock()
				for _, old := range evicted {
					old.closeStorage()
				}
				return sess, s.releaseFunc(sess)
			}
		}
		evicted := s.evictLocked(now)
		s.mu.Unlock()
		for _, old := range evicted {
			old.closeStorage()
		}

		initialized := false
		defer func() {
			if !initialized {
				s.mu.Lock()
				sess.active--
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
		return sess, s.releaseFunc(sess)
	}
}

func (s *Server) releaseFunc(sess *gameSession) func() {
	return func() {
		s.mu.Lock()
		sess.active--
		sess.lastAccess = time.Now()
		s.mu.Unlock()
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

func (s *Server) handleGame(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	gameID := r.URL.Path[len("/game/"):]
	if !isValidGameID(gameID) {
		http.Error(w, "invalid game id", http.StatusBadRequest)
		return
	}
	sess, release := s.sessionFor(gameID)
	defer release()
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
	r.Body = http.MaxBytesReader(w, r.Body, maxActionBodyBytes)
	var req struct {
		Action  string `json:"action"`
		Version *int64 `json:"version,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
			return
		}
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

func (s *Server) routes() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/assets/tileset.png", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		if _, err := w.Write(s.tileset); err != nil {
			log.Printf("write tileset: %v", err)
		}
	})
	mux.HandleFunc("/app/game.js", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/javascript")
		if _, err := w.Write(s.gameApp); err != nil {
			log.Printf("write game.js: %v", err)
		}
	})
	mux.HandleFunc("/app/dist/bundle.js", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/javascript")
		if _, err := w.Write(s.bundle); err != nil {
			log.Printf("write bundle.js: %v", err)
		}
	})
	mux.HandleFunc("/game/", s.handleGame)
	return mux
}

func main() {
	flag.Parse()
	levels := must.Bytes(os.ReadFile(path.Join(*dataPath, "levels.txt")))
	tileset := must.Bytes(os.ReadFile(path.Join(*dataPath, "assets/tileset.png")))
	index := must.Bytes(os.ReadFile(path.Join(*dataPath, "index.html")))
	gameApp := must.Bytes(os.ReadFile(path.Join(*dataPath, "app/game.js")))
	bundle := must.Bytes(os.ReadFile(path.Join(*dataPath, "app/dist/bundle.js")))

	bucket := os.Getenv("BUCKET")
	if bucket == "" {
		bucket = "sokoban-jaeyeom"
	}
	client, err := storage.NewClient(context.Background())
	if err != nil {
		log.Fatal(err)
	}
	defer func() {
		if err := client.Close(); err != nil {
			log.Printf("close storage client: %v", err)
		}
	}()

	s := &Server{
		games:         make(map[string]*logic.Game),
		storages:      make(map[string]logic.Storage),
		createStorage: newGCSStorageFactory(client, bucket),
		levels:        levels,
		tileset:       tileset,
		index:         index,
		gameApp:       gameApp,
		bundle:        bundle,
	}
	defer s.Close()

	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	httpServer := &http.Server{
		Addr:              ":" + port,
		Handler:           s.routes(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := httpServer.Shutdown(shutdownCtx); err != nil {
			log.Printf("server shutdown: %v", err)
		}
	}()

	if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
}
