package http

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/rs/cors"
	"go.opentelemetry.io/otel"
	"magnet-feed-sync/app/config"
	"magnet-feed-sync/app/downloads"
	"magnet-feed-sync/app/tracker"
	"magnet-feed-sync/app/tracker/providers"
	"magnet-feed-sync/app/types"
	"magnet-feed-sync/app/utils"
	watch_store "magnet-feed-sync/app/watch-store"
	"magnet-feed-sync/app/watcher"
)

type TaskCreator interface {
	CreateFromURL(ctx context.Context, url, location string, notify bool) (*tracker.FileMetadata, error)
	DownloadNow(ctx context.Context, source, location string) (string, error)
	RemoveTask(id string) error
	UpdateTaskLocation(id, location string) error
	UpdateTaskSettings(id string, notify *bool, location *string) (*tracker.FileMetadata, error)
	CheckFileForUpdates(ctx context.Context, fileId string)
	RefreshAll(ctx context.Context)
}

type downloadStore interface {
	Create(d *downloads.Download) error
	NewestBySource(source string) (*downloads.Download, error)
	CountPending() (int, error)
}

type notifier interface {
	Enabled() bool
}

type torrentLookup interface {
	TorrentStates(ctx context.Context, hashes []string) (map[string]types.TorrentState, error)
}

type FileStore interface {
	GetAll() ([]*tracker.FileMetadata, error)
	GetById(id string) (*tracker.FileMetadata, error)
}

type DownloadClient interface {
	SetLocation(taskID, location string) error
	GetLocations() []types.Location
	GetHashByMagnet(magnet string) (string, error)
	GetDefaultLocation() string
}

type BreakerSnapshotter interface {
	Snapshot() map[string]tracker.State
}

type RunStateReader interface {
	GetLastRun() (time.Time, bool, error)
}

type watchStore interface {
	Create(w *watcher.Watch) error
	Update(w *watcher.Watch) error
	Disable(id string) error
	Revive(id string) error
	GetAll() ([]*watcher.Watch, error)
	GetByID(id string) (*watcher.Watch, error)
	WatchesForCycle() ([]*watcher.Watch, error)
	SeenRows(watchID string) ([]watch_store.SeenRow, error)
	FileRejects(watchID string) ([]watcher.FileReject, error)
}

type searchEngine interface {
	Evaluate(ctx context.Context, w watcher.Watch) watcher.RunOutcome
}

type magnetResolver interface {
	Magnet(ctx context.Context, torrentID, query string) (string, error)
}

type Client struct {
	config          config.HttpConfig
	store           FileStore
	taskCreator     TaskCreator
	downloadClient  DownloadClient
	downloadStore   downloadStore
	torrents        torrentLookup
	notifier        notifier
	dryMode         bool
	breaker         BreakerSnapshotter
	runState        RunStateReader
	watches         watchStore
	engine          searchEngine
	magnets         magnetResolver
	staleRunAfter   time.Duration
	staleWatchAfter time.Duration
	startedAt       time.Time
}

type ClientCtx struct {
	Config          config.HttpConfig
	Store           FileStore
	TaskCreator     TaskCreator
	DownloadClient  DownloadClient
	DownloadStore   downloadStore
	TorrentLookup   torrentLookup
	Notifier        notifier
	DryMode         bool
	Breaker         BreakerSnapshotter
	RunState        RunStateReader
	WatchStore      watchStore
	Engine          searchEngine
	Magnets         magnetResolver
	StaleRunAfter   time.Duration
	StaleWatchAfter time.Duration
	StartedAt       time.Time
}

func NewClient(ctx *ClientCtx) *Client {
	// an unset window would make every run older than zero, pinning health to unhealthy
	staleRunAfter := ctx.StaleRunAfter
	if staleRunAfter <= 0 {
		staleRunAfter = defaultStaleRunAfter
	}

	staleWatchAfter := ctx.StaleWatchAfter
	if staleWatchAfter <= 0 {
		staleWatchAfter = defaultStaleRunAfter
	}

	return &Client{
		config:          ctx.Config,
		store:           ctx.Store,
		taskCreator:     ctx.TaskCreator,
		downloadClient:  ctx.DownloadClient,
		downloadStore:   ctx.DownloadStore,
		torrents:        ctx.TorrentLookup,
		notifier:        ctx.Notifier,
		dryMode:         ctx.DryMode,
		breaker:         ctx.Breaker,
		runState:        ctx.RunState,
		watches:         ctx.WatchStore,
		engine:          ctx.Engine,
		magnets:         ctx.Magnets,
		staleRunAfter:   staleRunAfter,
		staleWatchAfter: staleWatchAfter,
		startedAt:       ctx.StartedAt,
	}
}

func (c *Client) Start(ctx context.Context, done chan struct{}) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/files", c.handleFiles)
	mux.HandleFunc("POST /api/files", c.handleCreateFile)
	mux.HandleFunc("POST /api/downloads", c.handleCreateDownload)
	mux.HandleFunc("PATCH /api/files/{fileId}", c.handleUpdateFile)
	mux.HandleFunc("PATCH /api/files/{fileId}/refresh", c.handleRefreshFile)
	mux.HandleFunc("PATCH /api/files/refresh", c.handleRefreshAllFiles)
	mux.HandleFunc("DELETE /api/files/{fileId}", c.handleRemoveFiles)
	mux.HandleFunc("GET /api/file-locations", c.handleGetFileLocations)
	mux.HandleFunc("POST /api/file-locations", c.handleSetFileLocation)
	mux.HandleFunc("POST /api/watches", c.handleCreateWatch)
	mux.HandleFunc("GET /api/watches", c.handleWatches)
	mux.HandleFunc("GET /api/watches/{watchId}", c.handleWatch)
	mux.HandleFunc("PATCH /api/watches/{watchId}", c.handleUpdateWatch)
	mux.HandleFunc("DELETE /api/watches/{watchId}", c.handleRemoveWatch)
	mux.HandleFunc("POST /api/watches/{watchId}/search", c.handleWatchSearch)
	mux.HandleFunc("POST /api/search", c.handleSearch)
	mux.HandleFunc("GET /api/health", c.healthHandler)
	mux.HandleFunc("GET /", c.fileHandler)

	server := &http.Server{
		Addr: fmt.Sprintf(":%d", c.config.Port),
		Handler: cors.New(cors.Options{
			AllowedOrigins: []string{"*"},
			AllowedMethods: []string{"GET", "POST", "PATCH", "DELETE"},
		}).Handler(mux),
	}

	go func() {
		slog.Info("starting HTTP server", "addr", server.Addr)
		if err := server.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
			slog.Error("HTTP server error", "error", err)
		}
		slog.Info("HTTP server stopped")
	}()

	<-ctx.Done()

	shutdownCtx, shutdownRelease := context.WithTimeout(context.Background(), 10*time.Second)
	defer shutdownRelease()

	if err := server.Shutdown(shutdownCtx); err != nil {
		slog.Error("HTTP server shutdown error", "error", err)
	}
	slog.Info("HTTP server shutdown")

	close(done)
}

type FileMetadataResponse struct {
	ID               string    `json:"id"`
	OriginalUrl      string    `json:"originalUrl"`
	Name             string    `json:"name"`
	LastComment      string    `json:"lastComment"`
	LastSyncAt       time.Time `json:"lastSyncAt"`
	Magnet           string    `json:"magnet"`
	TorrentUpdatedAt time.Time `json:"torrentUpdatedAt"`
	Location         string    `json:"location"`
	Notify           bool      `json:"notify"`
}

func (c *Client) handleFiles(w http.ResponseWriter, r *http.Request) {
	ctx, span := otel.Tracer("http").Start(r.Context(), "GET /api/files")
	defer span.End()

	w.Header().Set("Content-Type", "application/json")

	files, err := c.store.GetAll()
	if err != nil {
		slog.ErrorContext(ctx, "failed to get files", "error", err)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	filesResponse := make([]FileMetadataResponse, 0, len(files))
	for _, f := range files {
		filesResponse = append(filesResponse, toResponse(f))
	}

	err = json.NewEncoder(w).Encode(filesResponse)
	if err != nil {
		slog.ErrorContext(ctx, "failed to encode files", "error", err)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
}

func toResponse(f *tracker.FileMetadata) FileMetadataResponse {
	return FileMetadataResponse{
		ID:               f.ID,
		Name:             f.Name,
		Magnet:           f.Magnet,
		Location:         f.Location,
		LastSyncAt:       f.LastSyncAt,
		OriginalUrl:      f.OriginalUrl,
		LastComment:      f.LastComment,
		TorrentUpdatedAt: f.TorrentUpdatedAt,
		Notify:           f.Notify,
	}
}

type CreateFileRequest struct {
	URL      string `json:"url"`
	Location string `json:"location"`
	Notify   bool   `json:"notify"`
}

func (c *Client) handleCreateFile(w http.ResponseWriter, r *http.Request) {
	ctx, span := otel.Tracer("http").Start(r.Context(), "POST /api/files")
	defer span.End()

	var req CreateFileRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		c.encodeError(ctx, w, http.StatusBadRequest, "invalid request body: "+err.Error())
		return
	}

	if req.URL == "" {
		c.encodeError(ctx, w, http.StatusBadRequest, "url is required")
		return
	}

	// dry mode is not a refusal here, unlike /api/downloads: the tracked row outlives the dry
	// run and the flag becomes live at the next real sweep
	if req.Notify && !c.notifyEnabled() {
		c.encodeError(ctx, w, http.StatusServiceUnavailable, notifyUnavailable)
		return
	}

	metadata, err := c.taskCreator.CreateFromURL(ctx, req.URL, req.Location, req.Notify)
	if err != nil {
		slog.ErrorContext(ctx, "failed to create file from URL", "error", err)
		code, reason := createFileFailure(err)
		c.encodeError(ctx, w, code, reason)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	if err := json.NewEncoder(w).Encode(toResponse(metadata)); err != nil {
		slog.ErrorContext(ctx, "failed to encode response", "error", err)
	}
}

type updateFileRequest struct {
	Notify   *bool   `json:"notify"`
	Location *string `json:"location"`
}

type moveResult struct {
	Moved  bool   `json:"moved"`
	Reason string `json:"reason,omitempty"`
}

type updateFileResponse struct {
	FileMetadataResponse
	Move *moveResult `json:"move,omitempty"`
}

func (c *Client) handleUpdateFile(w http.ResponseWriter, r *http.Request) {
	ctx, span := otel.Tracer("http").Start(r.Context(), "PATCH /api/files/{fileId}")
	defer span.End()

	var req updateFileRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		c.encodeError(ctx, w, http.StatusBadRequest, "invalid request body: "+err.Error())
		return
	}

	if req.Notify == nil && req.Location == nil {
		c.encodeError(ctx, w, http.StatusBadRequest, "nothing to update: pass notify and/or location")
		return
	}

	if req.Location != nil && !c.isKnownLocation(*req.Location) {
		c.encodeError(ctx, w, http.StatusBadRequest, "unknown location: "+*req.Location+", see GET /api/file-locations")
		return
	}

	fileID := r.PathValue("fileId")
	file, err := c.taskCreator.UpdateTaskSettings(fileID, req.Notify, req.Location)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			c.encodeError(ctx, w, http.StatusNotFound, "file not found")
			return
		}

		slog.ErrorContext(ctx, "failed to update file", "id", fileID, "error", err)
		c.encodeError(ctx, w, http.StatusInternalServerError, "failed to update file: "+err.Error())
		return
	}

	resp := updateFileResponse{FileMetadataResponse: toResponse(file)}
	if req.Location != nil {
		moved, reason := c.moveDownloadedFiles(ctx, file.Magnet, *req.Location)
		resp.Move = &moveResult{Moved: moved, Reason: reason}
	}

	c.encodeJSON(ctx, w, http.StatusOK, resp)
}

const (
	fileAlreadyTracked   = "file already tracked: change notify or location with PATCH /api/files/{id}"
	notifyUnavailable    = "notifications are not configured"
	notifyDryMode        = "dry mode: no download is created, so no event can be published"
	duplicateUnresolved  = "torrent already present and its hash could not be resolved from the source"
	notifyUnidentified   = "download created, but qbittorrent named no torrent for it, so no event can be published"
	unsupportedURL       = "unsupported URL: no tracker provider handles it; /api/files takes a tracker topic page, a magnet or .torrent link goes to /api/downloads"
	trackedAlreadyExists = "torrent already exists in qbittorrent: a tracked file adds its own download, so it cannot be created for a torrent that was added another way, e.g. through /api/downloads"
)

func createFileFailure(err error) (int, string) {
	if errors.Is(err, tracker.ErrProviderNotFound) {
		return http.StatusBadRequest, unsupportedURL
	}

	if errors.Is(err, types.ErrFileAlreadyTracked) {
		return http.StatusConflict, fileAlreadyTracked
	}

	if errors.Is(err, types.ErrTorrentAlreadyExists) {
		return http.StatusConflict, trackedAlreadyExists
	}

	var providerErr *providers.ProviderError
	if errors.As(err, &providerErr) {
		if providerErr.Kind == providers.KindPermanent {
			return http.StatusUnprocessableEntity, "tracker page unusable: " + err.Error()
		}

		return http.StatusBadGateway, "tracker unavailable: " + err.Error()
	}

	return http.StatusInternalServerError, err.Error()
}

const stateUnknown = "unknown"

var errNoTorrentLookup = errors.New("torrent lookup is not configured")

type CreateDownloadRequest struct {
	Source   string `json:"source"`
	Location string `json:"location"`
	Notify   bool   `json:"notify"`
}

type createDownloadResponse struct {
	Status     string `json:"status"`
	DownloadID string `json:"download_id,omitempty"`
	Subject    string `json:"subject,omitempty"`
}

type duplicateDownloadResponse struct {
	Status     string `json:"status"`
	Duplicate  bool   `json:"duplicate"`
	Hash       string `json:"hash"`
	State      string `json:"state"`
	Completed  bool   `json:"completed"`
	DownloadID string `json:"download_id,omitempty"`
	Subject    string `json:"subject,omitempty"`
}

type duplicateAdd struct {
	source   string
	location string
	hash     string
	state    types.TorrentState
	class    downloads.Classification
}

func (c *Client) handleCreateDownload(w http.ResponseWriter, r *http.Request) {
	ctx, span := otel.Tracer("http").Start(r.Context(), "POST /api/downloads")
	defer span.End()

	var req CreateDownloadRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		c.encodeError(ctx, w, http.StatusBadRequest, "invalid request body: "+err.Error())
		return
	}

	if !isValidDownloadSource(req.Source) {
		c.encodeError(ctx, w, http.StatusBadRequest, "source is required and must be a magnet or http(s) URL")
		return
	}

	location := req.Location
	if location == "" {
		location = c.downloadClient.GetDefaultLocation()
	}

	// refused before qbittorrent is touched: a promised event nobody can deliver is worse
	// than a rejected request, because the agent waits for it forever
	if req.Notify && c.refuseNotify(ctx, w) {
		return
	}

	hash, err := c.taskCreator.DownloadNow(ctx, req.Source, location)
	if err != nil {
		if errors.Is(err, types.ErrTorrentAlreadyExists) {
			c.answerDuplicate(ctx, w, req, location)
			return
		}

		slog.ErrorContext(ctx, "failed to create one-shot download", "error", err)
		c.encodeError(ctx, w, http.StatusInternalServerError, "failed to create download: "+err.Error())
		return
	}

	resp := createDownloadResponse{Status: statusOk}
	if req.Notify {
		// the add succeeded but qbittorrent named no torrent, so a row would be one the sweep
		// could never match: a refusal is the honest answer, an unmatchable row would publish a
		// false failure on the subject this caller was handed
		if hash == "" {
			// the source is not logged: a jackett `.torrent` link carries its api key in the query
			slog.ErrorContext(ctx, "download added but its torrent could not be identified")
			c.encodeError(ctx, w, http.StatusServiceUnavailable, notifyUnidentified)
			return
		}

		id, err := c.recordDownload(&downloads.Download{Source: req.Source, Location: location, Hash: hash})
		if err != nil {
			slog.ErrorContext(ctx, "failed to record download", "error", err)
			c.encodeError(ctx, w, http.StatusInternalServerError, "failed to record download: "+err.Error())
			return
		}

		resp.DownloadID = id
		resp.Subject = downloads.Subject(id)
	}

	c.encodeJSON(ctx, w, http.StatusCreated, resp)
}

// qbittorrent already holds the torrent, which is the outcome the caller wanted: the current
// state is answered inline so a finished one is not left waiting for an event that can never come
func (c *Client) answerDuplicate(ctx context.Context, w http.ResponseWriter, req CreateDownloadRequest, location string) {
	hash := c.duplicateHash(ctx, req.Source)
	if hash == "" {
		c.encodeError(ctx, w, http.StatusConflict, duplicateUnresolved)
		return
	}

	state, found, err := c.torrentState(ctx, hash)

	class := downloads.Classify(state, found)
	if err != nil {
		// a lookup that errored is never expressed as "not found", the same rule the sweep
		// follows: the 409 just proved the torrent is there, so classifying a terminal failure
		// here would answer it inline and write no row, leaving a `notify` caller with neither a
		// subject nor an event. Undecided instead, so the sweep publishes the real outcome
		class = downloads.Classification{}
	}

	resp := duplicateDownloadResponse{
		Status:    statusOk,
		Duplicate: true,
		Hash:      hash,
		State:     state.State,
		Completed: class.Completed(),
	}
	if !found {
		resp.State = stateUnknown
	}

	// a failed duplicate gets no row: the sweep would then publish a failure on a subject this
	// caller was never handed, while the body already carries the state inline
	if req.Notify && (!class.Terminal() || class.Completed()) {
		id, err := c.recordDuplicate(duplicateAdd{
			source:   req.Source,
			location: location,
			hash:     hash,
			state:    state,
			class:    class,
		})
		if err != nil {
			slog.ErrorContext(ctx, "failed to record duplicate download", "error", err)
			c.encodeError(ctx, w, http.StatusInternalServerError, "failed to record download: "+err.Error())
			return
		}

		if !class.Completed() {
			resp.DownloadID = id
			resp.Subject = downloads.Subject(id)
		}
	}

	c.encodeJSON(ctx, w, http.StatusOK, resp)
}

func (c *Client) duplicateHash(ctx context.Context, source string) string {
	// only a hex infohash can be matched against what torrents/info reports, the same guard the
	// download client applies: a base32 magnet hash would be answered as a state qbittorrent
	// never knows, so the caller would be told the download failed and handed no subject
	if strings.HasPrefix(source, "magnet:") {
		if hash := utils.ExtractBtihHash(source); utils.IsInfoHash(hash) {
			return hash
		}
	}

	if c.downloadStore == nil {
		return ""
	}

	// a re-run of the same agent task carries the same .torrent URL, which is the only handle
	// left once qbittorrent refuses to report the hash of a torrent it already holds
	row, err := c.downloadStore.NewestBySource(source)
	if err != nil {
		slog.ErrorContext(ctx, "failed to look up download by source", "error", err)
		return ""
	}
	if row == nil {
		return ""
	}

	return row.Hash
}

// the error is returned separately from the not-found flag: only a lookup that *succeeded* and
// did not list the hash means the torrent is gone, and that difference decides whether the
// caller is handed a terminal outcome or a subject
func (c *Client) torrentState(ctx context.Context, hash string) (types.TorrentState, bool, error) {
	if c.torrents == nil {
		return types.TorrentState{}, false, errNoTorrentLookup
	}

	states, err := c.torrents.TorrentStates(ctx, []string{hash})
	if err != nil {
		slog.ErrorContext(ctx, "failed to look up torrent state", "hash", hash, "error", err)
		return types.TorrentState{}, false, err
	}

	state, found := states[hash]

	return state, found, nil
}

func (c *Client) recordDuplicate(a duplicateAdd) (string, error) {
	d := &downloads.Download{Source: a.source, Location: a.location, Hash: a.hash}

	if a.class.Completed() {
		completedAt := time.Unix(a.state.CompletionOn, 0).UTC()
		publishedAt := time.Now()

		d.Status = a.class.Status
		d.Name = a.state.Name
		d.ContentPath = a.state.ContentPath
		d.Size = a.state.Size
		d.CompletedAt = &completedAt
		// already published as far as the sweep is concerned: the caller was just told inline
		d.PublishedAt = &publishedAt
	}

	return c.recordDownload(d)
}

func (c *Client) notifyEnabled() bool {
	return c.notifier != nil && c.notifier.Enabled()
}

func (c *Client) refuseNotify(ctx context.Context, w http.ResponseWriter) bool {
	if !c.notifyEnabled() || c.downloadStore == nil {
		c.encodeError(ctx, w, http.StatusServiceUnavailable, notifyUnavailable)
		return true
	}

	if c.dryMode {
		c.encodeError(ctx, w, http.StatusServiceUnavailable, notifyDryMode)
		return true
	}

	return false
}

func (c *Client) recordDownload(d *downloads.Download) (string, error) {
	id, err := c.newDownloadID()
	if err != nil {
		return "", err
	}

	d.ID = id
	if err := c.downloadStore.Create(d); err != nil {
		return "", err
	}

	return id, nil
}

func (c *Client) newDownloadID() (string, error) {
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", fmt.Errorf("generate download id: %w", err)
	}

	return hex.EncodeToString(buf[:]), nil
}

func isValidDownloadSource(source string) bool {
	return strings.HasPrefix(source, "magnet:") ||
		strings.HasPrefix(source, "http://") ||
		strings.HasPrefix(source, "https://")
}

func (c *Client) handleRemoveFiles(w http.ResponseWriter, r *http.Request) {
	ctx, span := otel.Tracer("http").Start(r.Context(), "DELETE /api/files/{fileId}")
	defer span.End()

	w.Header().Set("Content-Type", "application/json")

	fileId := r.PathValue("fileId")

	err := c.taskCreator.RemoveTask(fileId)
	if err != nil {
		slog.ErrorContext(ctx, "failed to remove files", "error", err)
		http.Error(w, "failed to remove file", http.StatusInternalServerError)
		return
	}

	w.WriteHeader(http.StatusOK)
}

func (c *Client) handleRefreshFile(w http.ResponseWriter, r *http.Request) {
	ctx, span := otel.Tracer("http").Start(r.Context(), "PATCH /api/files/{fileId}/refresh")
	defer span.End()

	w.Header().Set("Content-Type", "application/json")

	fileId := r.PathValue("fileId")
	c.taskCreator.CheckFileForUpdates(context.WithoutCancel(ctx), fileId)

	w.WriteHeader(http.StatusOK)
}

func (c *Client) handleRefreshAllFiles(w http.ResponseWriter, r *http.Request) {
	ctx, span := otel.Tracer("http").Start(r.Context(), "PATCH /api/files/refresh")
	defer span.End()

	w.Header().Set("Content-Type", "application/json")

	c.taskCreator.RefreshAll(context.WithoutCancel(ctx))

	w.WriteHeader(http.StatusOK)
}

func (c *Client) handleGetFileLocations(w http.ResponseWriter, r *http.Request) {
	ctx, span := otel.Tracer("http").Start(r.Context(), "GET /api/file-locations")
	defer span.End()

	w.Header().Set("Content-Type", "application/json")

	locations := c.downloadClient.GetLocations()
	err := json.NewEncoder(w).Encode(locations)
	if err != nil {
		slog.ErrorContext(ctx, "failed to encode locations", "error", err)
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

type SetFileLocationRequest struct {
	FileId   string `json:"fileId"`
	Location string `json:"location"`
}

// SetFileLocationResponse reports the stored location and whether the already-downloaded
// files were moved with it. A missing torrent is normal — the weekly cleanup removes
// completed ones from the client — so it is reported, not treated as a failure.
type SetFileLocationResponse struct {
	Location string `json:"location"`
	Moved    bool   `json:"moved"`
	Reason   string `json:"reason,omitempty"`
}

func (c *Client) handleSetFileLocation(w http.ResponseWriter, r *http.Request) {
	ctx, span := otel.Tracer("http").Start(r.Context(), "POST /api/file-locations")
	defer span.End()

	w.Header().Set("Content-Type", "application/json")

	var req SetFileLocationRequest
	err := json.NewDecoder(r.Body).Decode(&req)
	if err != nil {
		slog.ErrorContext(ctx, "failed to decode request", "error", err)
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	if !c.isKnownLocation(req.Location) {
		http.Error(w, "unknown location", http.StatusBadRequest)
		return
	}

	file, err := c.store.GetById(req.FileId)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			http.Error(w, "file not found", http.StatusNotFound)
			return
		}

		slog.ErrorContext(ctx, "failed to get file by id", "error", err)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	if file == nil {
		http.Error(w, "file not found", http.StatusNotFound)
		return
	}

	// the stored location decides where the next download goes, so it is recorded first
	// and never held hostage by the optional move below
	if err := c.taskCreator.UpdateTaskLocation(req.FileId, req.Location); err != nil {
		slog.ErrorContext(ctx, "failed to update file location", "error", err)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	resp := SetFileLocationResponse{Location: req.Location}
	resp.Moved, resp.Reason = c.moveDownloadedFiles(ctx, file.Magnet, req.Location)

	if err := json.NewEncoder(w).Encode(resp); err != nil {
		slog.ErrorContext(ctx, "failed to encode response", "error", err)
	}
}

func (c *Client) isKnownLocation(location string) bool {
	for _, known := range c.downloadClient.GetLocations() {
		if known.ID == location {
			return true
		}
	}

	return false
}

func (c *Client) moveDownloadedFiles(ctx context.Context, magnet, location string) (bool, string) {
	hash, err := c.downloadClient.GetHashByMagnet(magnet)
	if err != nil {
		if errors.Is(err, types.ErrTorrentNotFound) {
			return false, "torrent is no longer in the download client"
		}

		slog.ErrorContext(ctx, "failed to get hash by magnet", "error", err)
		return false, err.Error()
	}

	if err := c.downloadClient.SetLocation(hash, location); err != nil {
		slog.ErrorContext(ctx, "failed to set location", "error", err)
		return false, err.Error()
	}

	return true, ""
}

// the id becomes a NATS subject token: a dot or a space would corrupt it
const watchIDPatternSource = `^[a-z0-9_-]+$`

var watchIDPattern = regexp.MustCompile(watchIDPatternSource)

type watchRequest struct {
	ID           string   `json:"id"`
	Queries      []string `json:"queries"`
	Sources      []string `json:"sources"`
	IncludeRegex *string  `json:"include_regex"`
	ExcludeRegex *string  `json:"exclude_regex"`
	// matched against the torrent's file paths before publishing; empty means no check
	ExcludeFilesRegex *string    `json:"exclude_files_regex"`
	ExpiresAt         *time.Time `json:"expires_at"`
}

const (
	watchStateDisabled = "disabled"
	watchStateExpired  = "expired"
	watchStatePending  = "pending"
	watchStateActive   = "active"
)

type watchResponse struct {
	ID                string     `json:"id"`
	State             string     `json:"state"`
	Queries           []string   `json:"queries"`
	Sources           []string   `json:"sources"`
	IncludeRegex      string     `json:"include_regex"`
	ExcludeRegex      string     `json:"exclude_regex"`
	ExcludeFilesRegex string     `json:"exclude_files_regex"`
	Rev               int        `json:"rev"`
	SeededAt          *time.Time `json:"seeded_at"`
	ExpiresAt         *time.Time `json:"expires_at"`
	// without this a disabled watch reads exactly like a healthy one that finds nothing
	DisabledAt  *time.Time       `json:"disabled_at"`
	LastRunAt   *time.Time       `json:"last_run_at"`
	LastStatus  string           `json:"last_status"`
	Seen        []watchSeenItem  `json:"seen,omitempty"`
	FileRejects []fileRejectItem `json:"file_rejects,omitempty"`
}

type fileRejectItem struct {
	Source      string    `json:"source"`
	ID          string    `json:"id"`
	Title       string    `json:"title"`
	Pattern     string    `json:"pattern"`
	MatchedPath string    `json:"matched_path"`
	RejectedAt  time.Time `json:"rejected_at"`
}

type watchSeenItem struct {
	Source      string    `json:"source"`
	ID          string    `json:"id"`
	Title       string    `json:"title"`
	FirstSeenAt time.Time `json:"first_seen_at"`
}

func (c *Client) handleCreateWatch(w http.ResponseWriter, r *http.Request) {
	ctx, span := otel.Tracer("http").Start(r.Context(), "POST /api/watches")
	defer span.End()

	if !c.watchStoreReady(w) {
		return
	}

	req, ok := decodeWatchRequest(w, r)
	if !ok {
		return
	}

	watch := &watcher.Watch{ID: req.ID}
	c.applyWatchRequest(watch, req)

	if err := c.validateWatch(watch); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	existing, err := c.existingWatch(watch.ID)
	if err != nil {
		slog.ErrorContext(ctx, "failed to look up watch", "watch_id", watch.ID, "error", err)
		http.Error(w, "failed to create watch", http.StatusInternalServerError)
		return
	}

	switch {
	case existing == nil:
		if err := c.watches.Create(watch); err != nil {
			slog.ErrorContext(ctx, "failed to create watch", "watch_id", watch.ID, "error", err)
			http.Error(w, "failed to create watch", http.StatusInternalServerError)
			return
		}
	case existing.DisabledAt == nil:
		http.Error(w, "watch already exists", http.StatusConflict)
		return
	default:
		// re-creatable, else DELETE retires the id for good; watch_seen survives so nothing replays
		if !c.reviveWatch(ctx, w, watch) {
			return
		}
	}

	c.writeWatch(ctx, w, watch.ID, http.StatusCreated)
}

func (c *Client) reviveWatch(ctx context.Context, w http.ResponseWriter, watch *watcher.Watch) bool {
	if err := c.watches.Update(watch); err != nil {
		slog.ErrorContext(ctx, "failed to update disabled watch", "watch_id", watch.ID, "error", err)
		http.Error(w, "failed to create watch", http.StatusInternalServerError)

		return false
	}

	if err := c.watches.Revive(watch.ID); err != nil {
		slog.ErrorContext(ctx, "failed to revive watch", "watch_id", watch.ID, "error", err)
		http.Error(w, "failed to create watch", http.StatusInternalServerError)

		return false
	}

	return true
}

func (c *Client) handleWatches(w http.ResponseWriter, r *http.Request) {
	ctx, span := otel.Tracer("http").Start(r.Context(), "GET /api/watches")
	defer span.End()

	if !c.watchStoreReady(w) {
		return
	}

	watches, err := c.watches.GetAll()
	if err != nil {
		slog.ErrorContext(ctx, "failed to get watches", "error", err)
		http.Error(w, "failed to get watches", http.StatusInternalServerError)
		return
	}

	response := make([]watchResponse, 0, len(watches))
	for _, watch := range watches {
		response = append(response, toWatchResponse(watch))
	}

	c.encodeJSON(ctx, w, http.StatusOK, response)
}

func (c *Client) handleWatch(w http.ResponseWriter, r *http.Request) {
	ctx, span := otel.Tracer("http").Start(r.Context(), "GET /api/watches/{watchId}")
	defer span.End()

	if !c.watchStoreReady(w) {
		return
	}

	watch, ok := c.loadWatch(ctx, w, r.PathValue("watchId"))
	if !ok {
		return
	}

	response := toWatchResponse(watch)

	// the seen rows are what makes a silent seed inspectable
	seen, err := c.watches.SeenRows(watch.ID)
	if err != nil {
		slog.ErrorContext(ctx, "failed to get seen rows", "watch_id", watch.ID, "error", err)
		http.Error(w, "failed to get watch", http.StatusInternalServerError)
		return
	}
	for _, row := range seen {
		response.Seen = append(response.Seen, watchSeenItem{
			Source:      row.Source,
			ID:          row.ExternalID,
			Title:       row.Title,
			FirstSeenAt: row.FirstSeenAt,
		})
	}

	rejects, err := c.watches.FileRejects(watch.ID)
	if err != nil {
		slog.ErrorContext(ctx, "failed to get file rejects", "watch_id", watch.ID, "error", err)
		http.Error(w, "failed to get watch", http.StatusInternalServerError)
		return
	}
	for _, reject := range rejects {
		response.FileRejects = append(response.FileRejects, fileRejectItem{
			Source:      reject.Source,
			ID:          reject.ExternalID,
			Title:       reject.Title,
			Pattern:     reject.Pattern,
			MatchedPath: reject.MatchedPath,
			RejectedAt:  reject.RejectedAt,
		})
	}

	c.encodeJSON(ctx, w, http.StatusOK, response)
}

func (c *Client) handleUpdateWatch(w http.ResponseWriter, r *http.Request) {
	ctx, span := otel.Tracer("http").Start(r.Context(), "PATCH /api/watches/{watchId}")
	defer span.End()

	if !c.watchStoreReady(w) {
		return
	}

	req, ok := decodeWatchRequest(w, r)
	if !ok {
		return
	}

	watch, ok := c.loadWatch(ctx, w, r.PathValue("watchId"))
	if !ok {
		return
	}

	c.applyWatchRequest(watch, req)

	if err := c.validateWatch(watch); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	if err := c.watches.Update(watch); err != nil {
		if errors.Is(err, watch_store.ErrNotFound) {
			http.Error(w, "watch not found", http.StatusNotFound)
			return
		}

		slog.ErrorContext(ctx, "failed to update watch", "watch_id", watch.ID, "error", err)
		http.Error(w, "failed to update watch", http.StatusInternalServerError)
		return
	}

	c.writeWatch(ctx, w, watch.ID, http.StatusOK)
}

func (c *Client) handleRemoveWatch(w http.ResponseWriter, r *http.Request) {
	ctx, span := otel.Tracer("http").Start(r.Context(), "DELETE /api/watches/{watchId}")
	defer span.End()

	if !c.watchStoreReady(w) {
		return
	}

	watchID := r.PathValue("watchId")

	// soft delete: the seen set survives, so re-creating does not replay past announcements
	if err := c.watches.Disable(watchID); err != nil {
		if errors.Is(err, watch_store.ErrNotFound) {
			http.Error(w, "watch not found", http.StatusNotFound)
			return
		}

		slog.ErrorContext(ctx, "failed to disable watch", "watch_id", watchID, "error", err)
		http.Error(w, "failed to remove watch", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
}

func (c *Client) watchStoreReady(w http.ResponseWriter) bool {
	if c.watches == nil {
		http.Error(w, "watch store is not configured", http.StatusServiceUnavailable)
		return false
	}

	return true
}

func decodeWatchRequest(w http.ResponseWriter, r *http.Request) (watchRequest, bool) {
	var req watchRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return req, false
	}

	return req, true
}

func (c *Client) applyWatchRequest(watch *watcher.Watch, req watchRequest) {
	if req.Queries != nil {
		watch.Queries = trimmed(req.Queries)
	}
	if req.Sources != nil {
		watch.Sources = trimmed(req.Sources)
	}
	if req.IncludeRegex != nil {
		watch.IncludeRegex = *req.IncludeRegex
	}
	if req.ExcludeRegex != nil {
		watch.ExcludeRegex = *req.ExcludeRegex
	}
	if req.ExcludeFilesRegex != nil {
		watch.ExcludeFilesRegex = *req.ExcludeFilesRegex
	}
	if req.ExpiresAt != nil {
		watch.ExpiresAt = req.ExpiresAt
	}
	if len(watch.Sources) == 0 {
		watch.Sources = watcher.KnownSources()
	}
}

func (c *Client) validateWatch(watch *watcher.Watch) error {
	if !watchIDPattern.MatchString(watch.ID) {
		return fmt.Errorf("id must match %s", watchIDPatternSource)
	}

	if _, err := regexp.Compile(watch.ExcludeFilesRegex); err != nil {
		return fmt.Errorf("invalid exclude_files_regex: %w", err)
	}

	return c.validateSearchParams(watch)
}

func (c *Client) validateSearchParams(watch *watcher.Watch) error {
	if len(watch.Queries) == 0 {
		return errors.New("at least one non-empty query is required")
	}

	if _, err := regexp.Compile(watch.IncludeRegex); err != nil {
		return fmt.Errorf("invalid include_regex: %w", err)
	}

	if _, err := regexp.Compile(watch.ExcludeRegex); err != nil {
		return fmt.Errorf("invalid exclude_regex: %w", err)
	}

	for _, name := range watch.Sources {
		if !isKnownSource(name) {
			return fmt.Errorf("unknown source %q, known sources are %s", name, strings.Join(watcher.KnownSources(), ", "))
		}
	}

	return nil
}

func (c *Client) existingWatch(id string) (*watcher.Watch, error) {
	watch, err := c.watches.GetByID(id)
	if errors.Is(err, watch_store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	return watch, nil
}

func (c *Client) loadWatch(ctx context.Context, w http.ResponseWriter, id string) (*watcher.Watch, bool) {
	watch, err := c.watches.GetByID(id)
	if err != nil {
		if errors.Is(err, watch_store.ErrNotFound) {
			http.Error(w, "watch not found", http.StatusNotFound)
			return nil, false
		}

		slog.ErrorContext(ctx, "failed to get watch", "watch_id", id, "error", err)
		http.Error(w, "failed to get watch", http.StatusInternalServerError)

		return nil, false
	}

	return watch, true
}

func (c *Client) writeWatch(ctx context.Context, w http.ResponseWriter, id string, code int) {
	watch, err := c.watches.GetByID(id)
	if err != nil {
		slog.ErrorContext(ctx, "failed to load stored watch", "watch_id", id, "error", err)
		http.Error(w, "failed to load watch", http.StatusInternalServerError)
		return
	}

	c.encodeJSON(ctx, w, code, toWatchResponse(watch))
}

func (c *Client) encodeJSON(ctx context.Context, w http.ResponseWriter, code int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)

	if err := json.NewEncoder(w).Encode(payload); err != nil {
		slog.ErrorContext(ctx, "failed to encode response", "error", err)
	}
}

type errorResponse struct {
	IsError bool   `json:"isError"`
	Error   string `json:"error"`
}

func (c *Client) encodeError(ctx context.Context, w http.ResponseWriter, code int, reason string) {
	c.encodeJSON(ctx, w, code, errorResponse{IsError: true, Error: reason})
}

func watchState(watch *watcher.Watch) string {
	switch {
	case watch.DisabledAt != nil:
		return watchStateDisabled
	case watch.ExpiresAt != nil && !watch.ExpiresAt.After(time.Now()):
		return watchStateExpired
	case watch.LastRunAt == nil:
		return watchStatePending
	default:
		return watchStateActive
	}
}

func toWatchResponse(watch *watcher.Watch) watchResponse {
	return watchResponse{
		ID:                watch.ID,
		State:             watchState(watch),
		Queries:           watch.Queries,
		Sources:           watch.Sources,
		IncludeRegex:      watch.IncludeRegex,
		ExcludeRegex:      watch.ExcludeRegex,
		ExcludeFilesRegex: watch.ExcludeFilesRegex,
		Rev:               watch.Rev,
		SeededAt:          watch.SeededAt,
		ExpiresAt:         watch.ExpiresAt,
		DisabledAt:        watch.DisabledAt,
		LastRunAt:         watch.LastRunAt,
		LastStatus:        watch.LastStatus,
	}
}

func isKnownSource(name string) bool {
	for _, known := range watcher.KnownSources() {
		if known == name {
			return true
		}
	}

	return false
}

func trimmed(values []string) []string {
	var kept []string
	for _, value := range values {
		if trimmedValue := strings.TrimSpace(value); trimmedValue != "" {
			kept = append(kept, trimmedValue)
		}
	}

	return kept
}

const magnetUnavailable = "extto magnet resolver is not configured"

type searchResponse struct {
	WatchID string       `json:"watch_id"`
	Total   int          `json:"total"`
	Matched int          `json:"matched"`
	Raw     bool         `json:"raw"`
	Errors  []string     `json:"errors"`
	Items   []searchItem `json:"items"`
}

type searchItem struct {
	Source      string    `json:"source"`
	ID          string    `json:"id"`
	Title       string    `json:"title"`
	PageURL     string    `json:"page_url"`
	DownloadURL string    `json:"download_url"`
	Magnet      string    `json:"magnet"`
	MagnetError string    `json:"magnet_error"`
	Seeders     int       `json:"seeders"`
	PublishedAt time.Time `json:"published_at"`
	New         bool      `json:"new"`
}

func (c *Client) handleWatchSearch(w http.ResponseWriter, r *http.Request) {
	ctx, span := otel.Tracer("http").Start(r.Context(), "POST /api/watches/{watchId}/search")
	defer span.End()

	if !c.watchStoreReady(w) || !c.engineReady(w) {
		return
	}

	watch, ok := c.loadActiveWatch(ctx, w, r.PathValue("watchId"))
	if !ok {
		return
	}

	c.runSearch(ctx, w, r, *watch)
}

func (c *Client) handleSearch(w http.ResponseWriter, r *http.Request) {
	ctx, span := otel.Tracer("http").Start(r.Context(), "POST /api/search")
	defer span.End()

	if !c.engineReady(w) {
		return
	}

	req, ok := decodeWatchRequest(w, r)
	if !ok {
		return
	}

	// the file check runs only in the watcher cycle, so a pattern here would be silently ignored
	if req.ExcludeFilesRegex != nil && *req.ExcludeFilesRegex != "" {
		http.Error(w, "exclude_files_regex is not supported on ad-hoc search", http.StatusBadRequest)
		return
	}

	// no id: Evaluate then skips the seen set and reports everything matched as new
	watch := &watcher.Watch{}
	c.applyWatchRequest(watch, req)

	if err := c.validateSearchParams(watch); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	c.runSearch(ctx, w, r, *watch)
}

func (c *Client) runSearch(ctx context.Context, w http.ResponseWriter, r *http.Request, watch watcher.Watch) {
	o := c.engine.Evaluate(ctx, watch)

	// the pre-filter set is the only way to answer "why was I not woken by this"
	raw := r.URL.Query().Get("raw") == "true"
	results := o.Matched
	if raw {
		results = o.Raw
	}

	c.encodeJSON(ctx, w, http.StatusOK, searchResponse{
		WatchID: watch.ID,
		Total:   len(o.Raw),
		Matched: len(o.Matched),
		Raw:     raw,
		Errors:  errorMessages(o.Errs),
		// matched rows only: a magnet is a sequential signed round trip per row
		Items: c.searchItems(ctx, results, freshKeys(o.New), freshKeys(o.Matched)),
	})
}

func (c *Client) searchItems(
	ctx context.Context,
	results []watcher.SearchResult,
	fresh, matched map[string]struct{},
) []searchItem {
	items := make([]searchItem, 0, len(results))
	for _, result := range results {
		item := searchItem{
			Source:      result.Source,
			ID:          result.ExternalID,
			Title:       result.Title,
			PageURL:     result.PageURL,
			DownloadURL: result.DownloadURL,
			Seeders:     result.Seeders,
			PublishedAt: result.PublishedAt,
		}
		_, item.New = fresh[result.SeenKey()]

		// sequential: the signed call reuses the tokens of the search page just fetched
		if _, keep := matched[result.SeenKey()]; keep && result.Source == watcher.SourceExtto {
			item.Magnet, item.MagnetError = c.resolveMagnet(ctx, result)
		}

		items = append(items, item)
	}

	return items
}

func (c *Client) resolveMagnet(ctx context.Context, result watcher.SearchResult) (string, string) {
	if c.magnets == nil {
		return "", magnetUnavailable
	}

	magnet, err := c.magnets.Magnet(ctx, result.ExternalID, result.Query)
	if err != nil {
		slog.WarnContext(ctx, "failed to resolve magnet", "source", result.Source, "id", result.ExternalID, "error", err)

		return "", err.Error()
	}

	return magnet, ""
}

func (c *Client) loadActiveWatch(ctx context.Context, w http.ResponseWriter, id string) (*watcher.Watch, bool) {
	watches, err := c.watches.WatchesForCycle()
	if err != nil {
		slog.ErrorContext(ctx, "failed to load watches", "watch_id", id, "error", err)
		http.Error(w, "failed to get watch", http.StatusInternalServerError)

		return nil, false
	}

	for _, watch := range watches {
		if watch.ID == id {
			return watch, true
		}
	}

	http.Error(w, "watch not found", http.StatusNotFound)

	return nil, false
}

func (c *Client) engineReady(w http.ResponseWriter) bool {
	if c.engine == nil {
		http.Error(w, "search engine is not configured", http.StatusServiceUnavailable)
		return false
	}

	return true
}

func freshKeys(results []watcher.SearchResult) map[string]struct{} {
	keys := make(map[string]struct{}, len(results))
	for _, result := range results {
		keys[result.SeenKey()] = struct{}{}
	}

	return keys
}

func errorMessages(errs []error) []string {
	messages := make([]string, 0, len(errs))
	for _, err := range errs {
		messages = append(messages, err.Error())
	}

	return messages
}

const (
	statusOk        = "ok"
	statusDegraded  = "degraded"
	statusUnhealthy = "unhealthy"
	statusBlocked   = "blocked"
)

// defaultStaleRunAfter mirrors the fallback main.go uses when it cannot derive the window
// from the cron expression.
const defaultStaleRunAfter = 2 * time.Hour

// blockedUnhealthyAfter is how long a provider has to stay tripped before the service is
// unhealthy: the first trip is one bad hour at the tracker and only degrades; a circuit still
// open past the first probe is a real block worth paging for.
const blockedUnhealthyAfter = 2 * time.Hour

type healthResponse struct {
	Status    string            `json:"status"`
	Tracked   int               `json:"tracked"`
	Parked    int               `json:"parked"`
	Stale     int               `json:"stale"`
	LastRunAt *time.Time        `json:"last_run_at,omitempty"`
	Providers map[string]string `json:"providers"`
	Watches   *watchesHealth    `json:"watches,omitempty"`
	Downloads *downloadsHealth  `json:"downloads,omitempty"`
}

type watchesHealth struct {
	Active      int        `json:"active"`
	Pending     int        `json:"pending"`
	OldestRunAt *time.Time `json:"oldest_run_at,omitempty"`
	WithErrors  int        `json:"with_errors"`
}

type downloadsHealth struct {
	Pending int `json:"pending"`
}

func (c *Client) healthHandler(w http.ResponseWriter, r *http.Request) {
	ctx, span := otel.Tracer("http").Start(r.Context(), "GET /api/health")
	defer span.End()

	files, err := c.store.GetAll()
	if err != nil {
		slog.ErrorContext(ctx, "failed to get files", "error", err)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	// parked and stale are counted for the dashboard and never move the status: both are
	// about one tracked page, not about the service, and the bot has already said them
	now := time.Now()
	parked, stale := 0, 0
	for _, f := range files {
		if f.Parked() {
			parked++
		}
		if f.Stale(now) {
			stale++
		}
	}

	providerStates, blocked := c.providerStates(now)
	run := c.lastRun(ctx)
	watches, watchesDegraded := c.watchHealth(ctx)

	resp := healthResponse{
		Status:    statusOk,
		Tracked:   len(files),
		Parked:    parked,
		Stale:     stale,
		Providers: providerStates,
		Watches:   watches,
		Downloads: c.downloadHealth(ctx),
	}
	if run.present {
		resp.LastRunAt = &run.at
	}

	// degraded arm only, so it can never lower an unhealthy verdict reached elsewhere
	code := http.StatusOK
	switch {
	case blocked == blockedLong || c.runIsStale(run):
		resp.Status = statusUnhealthy
		code = http.StatusServiceUnavailable
	// a sweep that could not read the task list refreshed last_run_at without checking
	// anything, so staleness alone would report it as healthy
	case blocked == blockedFresh || (run.present && !run.ok) || watchesDegraded:
		resp.Status = statusDegraded
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)

	if err := json.NewEncoder(w).Encode(resp); err != nil {
		slog.ErrorContext(ctx, "failed to encode health response", "error", err)
	}
}

type blockedLevel int

const (
	blockedNone blockedLevel = iota
	blockedFresh
	blockedLong
)

// providerStates reports each provider's circuit and the worst block among them: a circuit
// that opened within blockedUnhealthyAfter is fresh, an older one is long.
func (c *Client) providerStates(now time.Time) (map[string]string, blockedLevel) {
	states := make(map[string]string)
	if c.breaker == nil {
		return states, blockedNone
	}

	worst := blockedNone
	for name, state := range c.breaker.Snapshot() {
		if !state.Tripped {
			states[name] = statusOk
			continue
		}

		states[name] = statusBlocked
		level := blockedFresh
		if !state.TrippedAt.IsZero() && now.Sub(state.TrippedAt) >= blockedUnhealthyAfter {
			level = blockedLong
		}
		if level > worst {
			worst = level
		}
	}

	return states, worst
}

func (c *Client) downloadHealth(ctx context.Context) *downloadsHealth {
	if c.downloadStore == nil {
		return nil
	}

	pending, err := c.downloadStore.CountPending()
	if err != nil {
		slog.ErrorContext(ctx, "failed to count pending downloads", "error", err)

		return nil
	}

	return &downloadsHealth{Pending: pending}
}

func (c *Client) watchHealth(ctx context.Context) (*watchesHealth, bool) {
	if c.watches == nil {
		return nil, false
	}

	// WatchesForCycle drops soft-deleted rows only, so expiry is filtered here
	watches, err := c.watches.WatchesForCycle()
	if err != nil {
		slog.ErrorContext(ctx, "failed to load watches for health", "error", err)

		return nil, true
	}

	now := time.Now()
	health := &watchesHealth{}
	stalePending := false
	for _, watch := range watches {
		if watch.ExpiresAt != nil && !watch.ExpiresAt.After(now) {
			continue
		}

		health.Active++
		if watch.LastStatus != "" {
			health.WithErrors++
		}
		// the grace runs from the watch's own creation, never from process start: the process
		// runs for weeks, so a start-time grace read every watch the agent created as degraded
		// until the next watcher tick and paged the operator each time
		if watch.LastRunAt == nil {
			health.Pending++
			if now.Sub(watch.CreatedAt) > c.staleWatchAfter {
				stalePending = true
			}

			continue
		}
		if health.OldestRunAt == nil || watch.LastRunAt.Before(*health.OldestRunAt) {
			at := *watch.LastRunAt
			health.OldestRunAt = &at
		}
	}

	return health, c.watchesAreDegraded(health, stalePending)
}

func (c *Client) watchesAreDegraded(health *watchesHealth, stalePending bool) bool {
	if stalePending || health.WithErrors > 0 {
		return true
	}

	return health.OldestRunAt != nil && time.Since(*health.OldestRunAt) > c.staleWatchAfter
}

type runInfo struct {
	at      time.Time
	ok      bool
	present bool
}

func (c *Client) lastRun(ctx context.Context) runInfo {
	if c.runState == nil {
		return runInfo{}
	}

	at, ok, err := c.runState.GetLastRun()
	if err != nil {
		slog.ErrorContext(ctx, "failed to read last run state", "error", err)
		return runInfo{}
	}

	return runInfo{at: at, ok: ok, present: !at.IsZero()}
}

func (c *Client) runIsStale(run runInfo) bool {
	if run.present {
		return time.Since(run.at) > c.staleRunAfter
	}

	// a freshly booted service has not run yet; the grace period starts at boot
	if c.startedAt.IsZero() {
		return false
	}

	return time.Since(c.startedAt) > c.staleRunAfter
}

func (c *Client) fileHandler(w http.ResponseWriter, r *http.Request) {
	fileMatcher := regexp.MustCompile(`^/.*\..+$`)
	if fileMatcher.MatchString(r.URL.Path) {
		http.ServeFile(w, r, fmt.Sprintf("%s/%s", c.config.BaseStaticPath, r.URL.Path[1:]))
		return
	}

	http.ServeFile(w, r, fmt.Sprintf("%s/%s", c.config.BaseStaticPath, "index.html"))
}
