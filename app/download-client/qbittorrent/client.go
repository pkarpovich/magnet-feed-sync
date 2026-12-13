package qbittorrent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	qbt "github.com/autobrr/go-qbittorrent"
	"magnet-feed-sync/app/config"
	"magnet-feed-sync/app/types"
	"magnet-feed-sync/app/utils"
)

// ErrTorrentAddFailed is shared by the 409 and the 415 branch of AddTorrentFromUrl, so only the
// message tail tells a duplicate from a torrent file qBittorrent refused to parse
const duplicateAddMarker = "conflicts detected"

type Client struct {
	qbt                *qbt.Client
	baseURL            string
	pollInterval       time.Duration
	defaultDestination string
}

func NewClient(config config.QBittorrentConfig) *Client {
	return &Client{
		qbt: qbt.NewClient(qbt.Config{
			Host:     config.URL,
			Username: config.Username,
			Password: config.Password,
		}),
		baseURL:            config.URL,
		pollInterval:       metadataPollInterval,
		defaultDestination: config.Destination,
	}
}

func (c *Client) CreateDownloadTask(url, destination string) (string, error) {
	res, err := c.qbt.AddTorrentFromUrl(url, map[string]string{"savepath": destination})
	if err != nil {
		if errors.Is(err, qbt.ErrTorrentAddFailed) && strings.Contains(err.Error(), duplicateAddMarker) {
			return "", fmt.Errorf("add torrent: %w", types.ErrTorrentAlreadyExists)
		}

		return "", fmt.Errorf("add torrent: %w", withoutSource(err, url))
	}

	// qbittorrent answers 200 with a failure count for a source it refused to take; without this
	// the magnet fallback below would hand back a hash for a torrent that was never added, and the
	// sweep would publish that as a torrent deleted by hand ten minutes later
	if res != nil && res.FailureCount > 0 && len(res.AddedTorrentIds) == 0 {
		return "", errors.New("add torrent: qbittorrent refused the source")
	}

	if res != nil && len(res.AddedTorrentIds) > 0 {
		return res.AddedTorrentIds[0], nil
	}

	if strings.HasPrefix(strings.ToLower(url), "magnet:") {
		// only a hex infohash can be matched against what torrents/info reports: a base32
		// magnet would be stored as a hash the sweep never finds and published as a false failure
		if hash := utils.ExtractBtihHash(url); utils.IsInfoHash(hash) {
			return hash, nil
		}
	}

	// the torrent is added; only `added_torrent_ids` is missing, which every qbittorrent below
	// the WebAPI version that introduced it omits by answering `text/plain`. The add is a success
	// for every caller that does not need the hash, and refusing it here would fail a plain
	// `.torrent` add outright. Callers that promise an event check for the empty hash instead
	return "", nil
}

// every add error the client library builds embeds the source verbatim, and a jackett `.torrent`
// link carries its api key in the query string, so the message is redacted here rather than at
// each caller that logs it. The library error stays underneath, so errors.Is still sees it
func withoutSource(err error, source string) error {
	redacted := utils.RedactURL(source)
	if source == "" || redacted == source {
		return err
	}

	return &sanitisedError{err: err, msg: strings.ReplaceAll(err.Error(), source, redacted)}
}

type sanitisedError struct {
	err error
	msg string
}

func (e *sanitisedError) Error() string { return e.msg }

func (e *sanitisedError) Unwrap() error { return e.err }

// the library joins the hashes into the query string of a GET torrents/info, ~41 chars each, so
// an unbounded pending set would eventually exceed the request-line limit of qbittorrent or any
// proxy in front of it — and one failed lookup aborts the whole sweep, stalling every pending row
const hashBatchSize = 100

func (c *Client) TorrentStates(ctx context.Context, hashes []string) (map[string]types.TorrentState, error) {
	states := make(map[string]types.TorrentState, len(hashes))

	for start := 0; start < len(hashes); start += hashBatchSize {
		end := min(start+hashBatchSize, len(hashes))

		torrents, err := c.qbt.GetTorrentsCtx(ctx, qbt.TorrentFilterOptions{Hashes: hashes[start:end]})
		if err != nil {
			return nil, fmt.Errorf("get torrents: %w", err)
		}

		for _, torrent := range torrents {
			states[torrent.Hash] = types.TorrentState{
				Hash:         torrent.Hash,
				Name:         torrent.Name,
				State:        string(torrent.State),
				ContentPath:  torrent.ContentPath,
				Progress:     torrent.Progress,
				CompletionOn: torrent.CompletionOn,
				Size:         torrent.Size,
			}
		}
	}

	return states, nil
}

func (c *Client) GetHashByMagnet(magnet string) (string, error) {
	torrents, err := c.qbt.GetTorrents(qbt.TorrentFilterOptions{})
	if err != nil {
		return "", fmt.Errorf("get torrents: %w", err)
	}

	wanted := utils.ExtractBtihHash(magnet)
	if wanted == "" {
		return "", fmt.Errorf("magnet carries no btih: %w", types.ErrTorrentNotFound)
	}
	for _, torrent := range torrents {
		if utils.ExtractBtihHash(torrent.MagnetURI) == wanted {
			return torrent.Hash, nil
		}
	}

	return "", types.ErrTorrentNotFound
}

func (c *Client) SetLocation(taskID, location string) error {
	if err := c.qbt.SetLocation([]string{taskID}, location); err != nil {
		return fmt.Errorf("set location: %w", err)
	}

	return nil
}

func (c *Client) GetLocations() []types.Location {
	return []types.Location{
		{ID: "/downloads/tv shows", Name: "TV Shows"},
		{ID: "/downloads/other", Name: "Other"},
		{ID: "/downloads/movies", Name: "Movies"},
		{ID: "/downloads/me", Name: "Me"},
		{ID: "/downloads/books", Name: "Books"},
		{ID: "/downloads/audiobooks", Name: "Audiobooks"},
		{ID: "/downloads/music", Name: "Music"},
		{ID: "/downloads/comics", Name: "Comics"},
		{ID: "/downloads/podcasts", Name: "Podcasts"},
		{ID: "/downloads/anime", Name: "Anime"},
		{ID: "/downloads/magazines", Name: "Magazines"},
		{ID: "/downloads/cinema-prep", Name: "Cinema Prep"},
	}
}

func (c *Client) GetDefaultLocation() string {
	return c.defaultDestination
}

const (
	metadataPollInterval = 2 * time.Second
	metadataMaxBody      = 4 << 20
)

// FetchFiles lists the file paths of a torrent from its metadata without downloading it. source is
// a magnet URI, a .torrent URL or an infohash. Errors name the step and the status only: the
// source and the response body can carry a magnet or an api key, which RedactURL would not mask.
// qbittorrent has no cancel for a lookup, so on a deadline the lookup stays pending there
func (c *Client) FetchFiles(ctx context.Context, source string) ([]string, error) {
	endpoint, err := url.JoinPath(c.baseURL, "api/v2/torrents/fetchMetadata")
	if err != nil {
		return nil, errors.New("fetch metadata: bad qbittorrent url")
	}

	httpClient := c.qbt.GetHTTPClient()
	if !c.hasSession(httpClient, endpoint) {
		if err := c.qbt.LoginCtx(ctx); err != nil {
			return nil, fmt.Errorf("fetch metadata: login: %w", ctxErrOr(ctx, err))
		}
	}

	reloggedIn := false
	for {
		status, body, err := postMetadata(ctx, httpClient, endpoint, source)
		if err != nil {
			return nil, fmt.Errorf("fetch metadata: request: %w", ctxErrOr(ctx, err))
		}

		switch status {
		case http.StatusOK:
			return parseMetadataFiles(body)
		case http.StatusAccepted:
			select {
			case <-ctx.Done():
				return nil, fmt.Errorf("fetch metadata: waiting: %w", ctx.Err())
			case <-time.After(c.pollInterval):
			}
		case http.StatusForbidden:
			if reloggedIn {
				return nil, errors.New("fetch metadata: status 403 after re-login")
			}
			reloggedIn = true
			if err := c.qbt.LoginCtx(ctx); err != nil {
				return nil, fmt.Errorf("fetch metadata: login: %w", ctxErrOr(ctx, err))
			}
		default:
			return nil, fmt.Errorf("fetch metadata: status %d", status)
		}
	}
}

func (c *Client) hasSession(httpClient *http.Client, endpoint string) bool {
	if httpClient.Jar == nil {
		return false
	}
	u, err := url.Parse(endpoint)
	if err != nil {
		return false
	}

	return len(httpClient.Jar.Cookies(u)) > 0
}

// a transport error is a *url.Error carrying the request url, so only the context cause survives
func ctxErrOr(ctx context.Context, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}

	return errors.New("transport error")
}

func postMetadata(ctx context.Context, httpClient *http.Client, endpoint, source string) (int, []byte, error) {
	form := url.Values{"source": {source}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := httpClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() {
		if err := resp.Body.Close(); err != nil {
			slog.Error("error closing response body", "error", err)
		}
	}()

	body, err := io.ReadAll(io.LimitReader(resp.Body, metadataMaxBody))
	if err != nil {
		return 0, nil, err
	}

	return resp.StatusCode, body, nil
}

func parseMetadataFiles(body []byte) ([]string, error) {
	var meta struct {
		Info struct {
			Files []struct {
				Path string `json:"path"`
			} `json:"files"`
		} `json:"info"`
	}
	if err := json.Unmarshal(body, &meta); err != nil {
		return nil, errors.New("fetch metadata: undecodable response")
	}
	if len(meta.Info.Files) == 0 {
		return nil, errors.New("fetch metadata: no files in response")
	}

	paths := make([]string, 0, len(meta.Info.Files))
	for _, f := range meta.Info.Files {
		if strings.TrimSpace(f.Path) == "" {
			return nil, errors.New("fetch metadata: blank file path")
		}
		paths = append(paths, f.Path)
	}

	return paths, nil
}
