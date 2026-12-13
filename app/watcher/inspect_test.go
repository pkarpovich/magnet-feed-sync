package watcher

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const badFiles = `(?i)\.(exe|iso)$`

type fakeLister struct {
	mu      sync.Mutex
	files   map[string][]string
	err     error
	block   bool
	sources []string
}

func (f *fakeLister) FetchFiles(ctx context.Context, source string) ([]string, error) {
	f.mu.Lock()
	f.sources = append(f.sources, source)
	f.mu.Unlock()

	if f.block {
		<-ctx.Done()

		return nil, ctx.Err()
	}
	if f.err != nil {
		return nil, f.err
	}

	return f.files[source], nil
}

func (f *fakeLister) calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return len(f.sources)
}

type fakeMagnets struct {
	err   error
	calls int
}

func (m *fakeMagnets) Magnet(_ context.Context, torrentID, _ string) (string, error) {
	m.calls++
	if m.err != nil {
		return "", m.err
	}

	return "magnet:?xt=urn:btih:" + torrentID, nil
}

func jackettResult(id, title string) SearchResult {
	return SearchResult{Source: "jackett", ExternalID: id, Title: title, DownloadURL: "http://j/" + id}
}

type inspectRig struct {
	store  *fakeStore
	pub    *fakePublisher
	source *fakeSource
	engine *Engine
	watch  *Watch
}

func newInspectRig(t *testing.T, pattern string, files fileLister, magnets magnetResolver, results ...SearchResult) *inspectRig {
	t.Helper()

	seeded := time.Now()
	w := &Watch{ID: "w", Queries: []string{"q"}, Sources: []string{"jackett"}, ExcludeFilesRegex: pattern, SeededAt: &seeded}
	store := newFakeStore(w)
	pub := &fakePublisher{}
	source := &fakeSource{name: "jackett", replies: []sourceReply{{results: results}}}

	return &inspectRig{
		store:  store,
		pub:    pub,
		source: source,
		watch:  w,
		engine: NewEngine(EngineDeps{Sources: []SearchSource{source}, Store: store, Publisher: pub, Files: files, Magnets: magnets}),
	}
}

func (r *inspectRig) cycle(t *testing.T) {
	t.Helper()
	require.NoError(t, r.engine.RunCycle(context.Background()))
}

func TestInspectEmptyPatternDoesNotLookup(t *testing.T) {
	lister := &fakeLister{}
	rig := newInspectRig(t, "", lister, nil, jackettResult("1", "A"))

	rig.cycle(t)

	assert.Zero(t, lister.calls())
	require.Len(t, rig.pub.published, 1)
	assert.Empty(t, rig.pub.published[0].Unverified)
}

func TestInspectSeedRunDoesNotLookup(t *testing.T) {
	lister := &fakeLister{}
	rig := newInspectRig(t, badFiles, lister, nil, jackettResult("1", "A"))
	rig.watch.SeededAt = nil

	rig.cycle(t)

	assert.Zero(t, lister.calls())
	assert.Empty(t, rig.pub.published)
}

func TestInspectRejectsAndRemembers(t *testing.T) {
	lister := &fakeLister{files: map[string][]string{"http://j/1": {"dir/setup.EXE"}, "http://j/2": {"a.mkv"}}}
	rig := newInspectRig(t, badFiles, lister, nil, jackettResult("1", "Fake"), jackettResult("2", "Real"))

	rig.cycle(t)

	require.Len(t, rig.pub.published, 1)
	assert.Equal(t, []SearchResult{jackettResult("2", "Real")}, rig.pub.published[0].New)
	assert.Len(t, rig.pub.published[0].Matched, 2)
	assert.Len(t, rig.pub.published[0].Raw, 2)
	assert.Empty(t, rig.pub.published[0].Unverified)
	assert.Equal(t, []string{"Real"}, rig.store.seenTitles("w"))
	require.Len(t, rig.store.rejects["w"], 1)
	assert.Equal(t, "dir/setup.EXE", rig.store.rejects["w"][0].MatchedPath)
	assert.Equal(t, badFiles, rig.store.rejects["w"][0].Pattern)

	rig.source.replies = []sourceReply{{results: []SearchResult{jackettResult("1", "Fake")}}}
	before := lister.calls()
	rig.cycle(t)

	assert.Equal(t, before, lister.calls(), "a reject with the same pattern needs no lookup")
	assert.Len(t, rig.pub.published, 1)
}

func TestInspectPatternChangeReinspects(t *testing.T) {
	lister := &fakeLister{files: map[string][]string{"http://j/1": {"a.iso"}}}
	rig := newInspectRig(t, badFiles, lister, nil, jackettResult("1", "Fake"))
	rig.cycle(t)
	require.Empty(t, rig.pub.published)

	rig.watch.ExcludeFilesRegex = `\.exe$`
	rig.source.replies = []sourceReply{{results: []SearchResult{jackettResult("1", "Fake")}}}
	rig.cycle(t)

	assert.Equal(t, 2, lister.calls())
	require.Len(t, rig.pub.published, 1)
	assert.Equal(t, `\.exe$`, rig.watch.ExcludeFilesRegex)
}

func TestInspectUnverifiedReasons(t *testing.T) {
	tests := []struct {
		name   string
		lister fileLister
		result SearchResult
	}{
		{"lookup error", &fakeLister{err: errors.New("boom")}, jackettResult("1", "A")},
		{"no source", &fakeLister{}, SearchResult{Source: "jackett", ExternalID: "1", Title: "A"}},
		{"nil lister", nil, jackettResult("1", "A")},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rig := newInspectRig(t, badFiles, tt.lister, nil, tt.result)

			rig.cycle(t)

			require.Len(t, rig.pub.published, 1)
			assert.Contains(t, rig.pub.published[0].Unverified, tt.result.SeenKey())
			assert.Equal(t, []string{"A"}, rig.store.seenTitles("w"))
		})
	}
}

func TestInspectTimeoutIsUnverified(t *testing.T) {
	lister := &fakeLister{block: true}
	rig := newInspectRig(t, badFiles, lister, nil, jackettResult("1", "A"))
	rig.engine.inspectTimeout = 10 * time.Millisecond

	rig.cycle(t)

	require.Len(t, rig.pub.published, 1)
	assert.Contains(t, rig.pub.published[0].Unverified, jackettResult("1", "A").SeenKey())
}

func TestInspectCapPerCycle(t *testing.T) {
	var results []SearchResult
	for i := 0; i < maxInspectionsPerCycle+2; i++ {
		results = append(results, jackettResult(fmt.Sprint(i), fmt.Sprint("T", i)))
	}
	lister := &fakeLister{}
	rig := newInspectRig(t, badFiles, lister, nil, results...)

	rig.cycle(t)

	assert.Equal(t, maxInspectionsPerCycle, lister.calls())
	require.Len(t, rig.pub.published, 1)
	assert.Len(t, rig.pub.published[0].Unverified, 2)

	rig.source.replies = []sourceReply{{results: append(results, jackettResult("x", "New"))}}
	rig.cycle(t)

	assert.Equal(t, maxInspectionsPerCycle+1, lister.calls(), "the counter resets with the cycle")
}

func TestInspectExttoUsesMagnetAndBudget(t *testing.T) {
	seeded := time.Now()
	w := &Watch{ID: "w", Queries: []string{"q"}, Sources: []string{"extto"}, ExcludeFilesRegex: badFiles, SeededAt: &seeded}
	store := newFakeStore(w)
	pub := &fakePublisher{}
	res := SearchResult{Source: "extto", ExternalID: "77", Title: "E", Query: "q"}
	source := &fakeSource{name: "extto", replies: []sourceReply{{results: []SearchResult{res}}}}
	magnets := &fakeMagnets{err: errors.New("solver down")}
	lister := &fakeLister{files: map[string][]string{"magnet:?xt=urn:btih:77": {"a.exe"}}}
	engine := NewEngine(EngineDeps{Sources: []SearchSource{source}, Store: store, Publisher: pub, Files: lister, Magnets: magnets})

	require.NoError(t, engine.RunCycle(context.Background()))

	assert.Equal(t, 1, magnets.calls)
	assert.Zero(t, lister.calls())
	assert.EqualValues(t, 1, engine.attempts.Load())
	require.Len(t, pub.published, 1)
	assert.Contains(t, pub.published[0].Unverified, res.SeenKey())

	magnets.err = nil
	store.seen = map[string]map[string]SearchResult{}
	source.replies = []sourceReply{{results: []SearchResult{res}}}
	require.NoError(t, engine.RunCycle(context.Background()))

	assert.Equal(t, 1, lister.calls())
	assert.Len(t, pub.published, 1)
	require.Len(t, store.rejects["w"], 1)
}

func TestInspectExttoWithoutResolverIsUnverified(t *testing.T) {
	seeded := time.Now()
	w := &Watch{ID: "w", Queries: []string{"q"}, Sources: []string{"extto"}, ExcludeFilesRegex: badFiles, SeededAt: &seeded}
	res := SearchResult{Source: "extto", ExternalID: "77", Title: "E"}
	pub := &fakePublisher{}
	engine := NewEngine(EngineDeps{
		Sources:   []SearchSource{&fakeSource{name: "extto", replies: []sourceReply{{results: []SearchResult{res}}}}},
		Store:     newFakeStore(w),
		Publisher: pub,
		Files:     &fakeLister{},
	})

	require.NoError(t, engine.RunCycle(context.Background()))

	require.Len(t, pub.published, 1)
	assert.Contains(t, pub.published[0].Unverified, res.SeenKey())
}

func TestInspectParentCancelledPublishesNothing(t *testing.T) {
	lister := &fakeLister{block: true}
	rig := newInspectRig(t, badFiles, lister, nil, jackettResult("1", "A"))
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(20*time.Millisecond, cancel)

	require.NoError(t, rig.engine.RunCycle(ctx))

	assert.Empty(t, rig.pub.published)
	assert.Empty(t, rig.store.seenTitles("w"))
}

func TestInspectRejectReadFailure(t *testing.T) {
	lister := &fakeLister{files: map[string][]string{}}
	rig := newInspectRig(t, badFiles, lister, nil, jackettResult("1", "A"))
	rig.store.rejectsErr = errors.New("read rejects broke")

	rig.cycle(t)

	assert.Equal(t, 1, lister.calls())
	require.Len(t, rig.pub.published, 1)
	assert.Contains(t, rig.store.statuses["w"], "read rejects broke")
}

func TestInspectRejectWriteFailureStillDrops(t *testing.T) {
	lister := &fakeLister{files: map[string][]string{"http://j/1": {"a.exe"}}}
	rig := newInspectRig(t, badFiles, lister, nil, jackettResult("1", "Fake"))
	rig.store.rejectFileErr = errors.New("write rejects broke")

	rig.cycle(t)

	assert.Empty(t, rig.pub.published)
	assert.Contains(t, rig.store.statuses["w"], "write rejects broke")
}

func TestInspectNilListerKeepsCachedRejects(t *testing.T) {
	rig := newInspectRig(t, badFiles, nil, nil, jackettResult("1", "Fake"), jackettResult("2", "Other"))
	rig.store.rejects = map[string][]FileReject{"w": {{Source: "jackett", ExternalID: "1", Pattern: badFiles}}}

	rig.cycle(t)

	require.Len(t, rig.pub.published, 1)
	assert.Equal(t, []SearchResult{jackettResult("2", "Other")}, rig.pub.published[0].New)
	assert.Contains(t, rig.pub.published[0].Unverified, jackettResult("2", "Other").SeenKey())
}

func TestInspectAllRejectedDoesNothing(t *testing.T) {
	lister := &fakeLister{files: map[string][]string{"http://j/1": {"a.exe"}}}
	rig := newInspectRig(t, badFiles, lister, nil, jackettResult("1", "Fake"))
	rig.engine.messages = nil

	rig.cycle(t)

	assert.Empty(t, rig.pub.published)
	assert.Empty(t, rig.store.seenTitles("w"))
}

func TestInspectPrefersMagnetGUID(t *testing.T) {
	magnet := "magnet:?xt=urn:btih:abc"
	lister := &fakeLister{files: map[string][]string{magnet: {"a.mkv"}}}
	res := SearchResult{Source: "jackett", ExternalID: magnet, Title: "T", DownloadURL: "http://j/dl"}
	rig := newInspectRig(t, badFiles, lister, nil, res)

	rig.cycle(t)

	assert.Equal(t, []string{magnet}, lister.sources)
	require.Len(t, rig.pub.published, 1)
	assert.False(t, strings.Contains(fmt.Sprint(rig.store.statuses["w"]), "magnet"))
}

func TestInspectInvalidPatternPublishesUnverified(t *testing.T) {
	lister := &fakeLister{}
	rig := newInspectRig(t, "(", lister, nil, jackettResult("1", "A"))

	rig.cycle(t)

	assert.Zero(t, lister.calls())
	require.Len(t, rig.pub.published, 1)
	assert.NotEmpty(t, rig.store.statuses["w"])
}
