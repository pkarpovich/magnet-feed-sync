package watcher

import (
	"context"
	"errors"
	"log/slog"
	"regexp"
	"strings"
	"time"
)

const (
	maxInspectionsPerCycle = 10
	inspectionTimeout      = 45 * time.Second
)

const (
	reasonNoSource    = "no source"
	reasonCap         = "cap"
	reasonTimeout     = "timeout"
	reasonQBittorrent = "qbittorrent"
	reasonResolve     = "resolve"
)

type fileLister interface {
	FetchFiles(ctx context.Context, source string) ([]string, error)
}

type magnetResolver interface {
	Magnet(ctx context.Context, torrentID, query string) (string, error)
}

type inspection struct {
	survivors  []SearchResult
	unverified map[string]struct{}
	errs       []string
}

type verdict struct {
	rejected    bool
	matchedPath string
	reason      string
}

// the result is dropped only for a pattern match; any failure to look publishes it unverified,
// since a search result can disappear before the next cycle
func (e *Engine) inspectNew(ctx context.Context, w Watch, fresh []SearchResult) (inspection, bool) {
	var res inspection

	pattern, err := e.compile(w.ExcludeFilesRegex, true)
	if err != nil {
		res.errs = append(res.errs, err.Error())
		res.survivors = fresh
		res.unverified = make(map[string]struct{}, len(fresh))
		for _, r := range fresh {
			res.unverified[r.SeenKey()] = struct{}{}
		}

		return res, true
	}

	known := e.knownRejects(w, &res)

	for _, r := range fresh {
		if p, ok := known[r.SeenKey()]; ok && p == w.ExcludeFilesRegex {
			continue
		}

		v := e.check(ctx, pattern, r)
		if ctx.Err() != nil {
			return inspection{}, false
		}

		if v.rejected {
			e.recordReject(w, r, v.matchedPath, &res)

			continue
		}

		if v.reason != "" {
			slog.WarnContext(ctx, "watch result published unverified",
				"watch_id", w.ID, "source", r.Source, "title", r.Title, "reason", v.reason)

			if res.unverified == nil {
				res.unverified = make(map[string]struct{})
			}
			res.unverified[r.SeenKey()] = struct{}{}
		}

		res.survivors = append(res.survivors, r)
	}

	return res, true
}

func (e *Engine) knownRejects(w Watch, res *inspection) map[string]string {
	rejects, err := e.store.FileRejects(w.ID)
	if err != nil {
		res.errs = append(res.errs, err.Error())

		return nil
	}

	known := make(map[string]string, len(rejects))
	for _, rej := range rejects {
		known[rej.Source+seenKeySeparator+rej.ExternalID] = rej.Pattern
	}

	return known
}

func (e *Engine) recordReject(w Watch, r SearchResult, matchedPath string, res *inspection) {
	slog.Info("watch result rejected by file check",
		"watch_id", w.ID, "source", r.Source, "title", r.Title, "matched_path", matchedPath)

	err := e.store.RejectFile(w.ID, FileReject{
		Source:      r.Source,
		ExternalID:  r.ExternalID,
		Title:       r.Title,
		Pattern:     w.ExcludeFilesRegex,
		MatchedPath: matchedPath,
	})
	if err != nil {
		res.errs = append(res.errs, err.Error())
	}
}

func (e *Engine) check(ctx context.Context, pattern *regexp.Regexp, r SearchResult) verdict {
	if e.files == nil || !e.hasSource(r) {
		return verdict{reason: reasonNoSource}
	}

	if int(e.attempts.Add(1)) > maxInspectionsPerCycle {
		return verdict{reason: reasonCap}
	}

	attemptCtx, cancel := context.WithTimeout(ctx, e.inspectTimeout)
	defer cancel()

	source, reason := e.sourceFor(attemptCtx, r)
	if reason != "" {
		return verdict{reason: reason}
	}

	paths, err := e.files.FetchFiles(attemptCtx, source)
	if err != nil {
		return verdict{reason: failureReason(attemptCtx, err, reasonQBittorrent)}
	}

	for _, p := range paths {
		if pattern.MatchString(p) {
			return verdict{rejected: true, matchedPath: p}
		}
	}

	return verdict{}
}

func (e *Engine) hasSource(r SearchResult) bool {
	switch r.Source {
	case sourceJackett:
		return strings.HasPrefix(r.ExternalID, "magnet:") || r.DownloadURL != ""
	case SourceExtto:
		return e.magnets != nil
	default:
		return false
	}
}

func (e *Engine) sourceFor(ctx context.Context, r SearchResult) (string, string) {
	if r.Source == SourceExtto {
		magnet, err := e.magnets.Magnet(ctx, r.ExternalID, r.Query)
		if err != nil {
			return "", failureReason(ctx, err, reasonResolve)
		}

		return magnet, ""
	}

	if strings.HasPrefix(r.ExternalID, "magnet:") {
		return r.ExternalID, ""
	}

	return r.DownloadURL, ""
}

func failureReason(ctx context.Context, err error, fallback string) string {
	if ctx.Err() != nil || errors.Is(err, context.DeadlineExceeded) {
		return reasonTimeout
	}

	return fallback
}
