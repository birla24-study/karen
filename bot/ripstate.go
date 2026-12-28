package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"

	apputils "main/utils"
	"main/utils/structs"
	"main/utils/task"
)

// RipState holds every piece of mutable state that is scoped to a single rip
// (one queued download request). Historically these lived as package globals and
// were reset at the top of runDownload before each serial rip. With task-level
// concurrency two rips can be in flight at once (a head downloading while a
// borrower downloads, or a finished rip uploading while the next downloads), so
// the state must be per-rip instead of global.
//
// State is carried through the existing ctx that already threads into the rip
// functions. Code obtains its RipState via ripStateFrom(ctx); when ctx carries
// none (CLI single-shot mode, or task-concurrency disabled) the accessors fall
// back to the package globals so behavior is byte-identical to before.
type RipState struct {
	// Download-mode flags, formerly the dl_* package globals.
	Atmos          bool
	AAC            bool
	Select         bool
	Song           bool
	NoCache        bool
	TargetAudio    string // exact HLS variant Audio group ID (from Ask mode)
	ForceRedBook   bool   // enforce 16-bit/44.1 kHz ALAC (ffmpeg resample if needed)
	UseWebPlayback bool   // force /webplayback AAC-LC (e.g. Ask mode on AAC-only track)

	// Per-request conversion overrides, formerly mutated on the global Config.
	ConvertAfterDownload       bool
	ConvertFormat              string
	ConvertKeepOriginal        bool
	ConvertSkipLossyToLossless bool

	// Prefs is the issuing user's saved rip profile, or nil for the CLI / no-profile
	// path. ripConfig() overlays its set fields onto the per-rip Config copy so a
	// user's saved lyrics/cover/quality/etc. choices take effect without mutating the
	// global Config or disturbing concurrent rips by other users. nil → no overlay,
	// behavior is byte-identical to before.
	Prefs *UserPrefs

	Counter structs.Counter

	okDictMu sync.Mutex
	okDict   map[string]map[int]struct{}

	coverCacheMu sync.Mutex
	coverCache   map[string][]byte

	probeCacheMu sync.Mutex
	probeCache   map[string]probedAudioSpec

	pathsMu sync.Mutex
	paths   []string

	// held tracks the files this rip has registered in the global in-use registry
	// (inUseFiles) and not yet released, so releaseAllHeld can drop exactly this
	// rip's outstanding refs — including for failed/cancelled rips — without
	// double-decrementing paths a mid-rip flush already released. Guarded by heldMu.
	heldMu sync.Mutex
	held   map[string]int

	metaMu sync.Mutex
	meta   map[string]AudioMeta

	failMu   sync.Mutex
	failures []string

	// releaseWarnings contains only the FINAL result of the cheap post-release
	// reconciliation pass. Attempt-level failures live in failures above; keeping
	// this separate means a track that succeeds on retry does not produce a false
	// "incomplete release" warning to the user.
	releaseWarnMu sync.Mutex
	releaseWarnings []string

	// WrapperBudget caps concurrent tracks for this rip. The value is derived from
	// the account count reported by the shared v2 wrapper-manager. The head uses all
	// account slots; a borrower is granted a smaller share by the scheduler.
	WrapperBudget int

	// Live track accounting the scheduler reads to make its lend decision (head
	// remaining-tracks threshold). planTracks sets totalTracks to the rip's full
	// planned track count ONCE, up front; trackDone increments doneTracks as each
	// finishes. remainingTracks() = total - done = album tracks not yet finished.
	// (totalTracks must be the whole plan, not the in-flight count — the launch
	// loop is gated by the wrapper semaphore, so incrementing per-launch would cap
	// the total at ~pool size and the head's remaining would never exceed it.)
	// Read from the scheduler goroutine while the rip writes, so both are atomic.
	totalTracks        atomic.Int64
	doneTracks         atomic.Int64
	plannedTracksFixed atomic.Bool

	// progressFactory builds the per-track progress callback for the status board.
	progressMu      sync.RWMutex
	progressFactory func(track *task.Track) apputils.ProgressFunc

	// --- 1-by-1 streaming state ---
	streamMu        sync.Mutex
	trackReadyFn    func(ctx context.Context, path string) bool
	streamedCount   int
	streamedPaths   map[string]bool
	streamedMetas   []AudioMeta
	collectionTitle string
	releasesDone    atomic.Int64

	// --- resume / checkpoint state ---
	TransferID     string
	skipMu         sync.RWMutex
	skipTrackIDs   map[string]bool
	skipAlbumIDs   map[string]bool
	skippedTracks  atomic.Int64
	onAlbumDone    func(albumID string)
	onTotalPlanned func(total int)
}

type probedAudioSpec struct {
	codec      string
	sampleRate int
	bitDepth   int
}

func newRipState() *RipState {
	return &RipState{
		okDict:     make(map[string]map[int]struct{}),
		meta:       make(map[string]AudioMeta),
		held:       make(map[string]int),
		coverCache: make(map[string][]byte),
		probeCache: make(map[string]probedAudioSpec),
	}
}

// inUseFiles is a process-global reference count of source files that an active
// rip has downloaded and still needs on disk for delivery. It exists because the
// download folder is content-keyed (…/<artist>/<album>), so concurrent rips of the
// same album — and a rip's own trailing cleanup firing while a *different* rip is
// still uploading — would otherwise delete files out from under an in-flight
// upload (observed as "open …: no such file or directory" mid-delivery). Every
// deleter (cleanupDownloadsIfNeeded, the mid-rip flush, the periodic purge, the
// --no-cache re-rip) consults this before unlinking, and skips anything still held.
var inUseFiles = struct {
	mu  sync.Mutex
	ref map[string]int
}{ref: make(map[string]int)}

// inUseKey normalizes a path so the same file registered via differently-formed
// paths (relative vs absolute) maps to one ref entry.
func inUseKey(p string) string {
	if abs, err := filepath.Abs(p); err == nil {
		return filepath.Clean(abs)
	}
	return filepath.Clean(p)
}

func retainInUse(p string) {
	if p == "" {
		return
	}
	k := inUseKey(p)
	inUseFiles.mu.Lock()
	inUseFiles.ref[k]++
	inUseFiles.mu.Unlock()
}

// releaseInUse drops one global ref on p and returns the remaining count.
func releaseInUse(p string) int {
	if p == "" {
		return 0
	}
	k := inUseKey(p)
	inUseFiles.mu.Lock()
	defer inUseFiles.mu.Unlock()
	if inUseFiles.ref[k] > 0 {
		inUseFiles.ref[k]--
		if inUseFiles.ref[k] == 0 {
			delete(inUseFiles.ref, k)
			return 0
		}
		return inUseFiles.ref[k]
	}
	return 0
}

// releaseAndRemoveInUse drops one global ref on p and, if the remaining count
// reaches 0, unlinks p while holding inUseFiles.mu so another concurrent rip
// cannot retain and reuse p between the refcount check and os.Remove.
func releaseAndRemoveInUse(p string) bool {
	if p == "" {
		return false
	}
	k := inUseKey(p)
	inUseFiles.mu.Lock()
	defer inUseFiles.mu.Unlock()
	if inUseFiles.ref[k] > 0 {
		inUseFiles.ref[k]--
		if inUseFiles.ref[k] > 0 {
			return false
		}
		delete(inUseFiles.ref, k)
	}
	return os.Remove(p) == nil
}

// isInUse reports whether any active rip still needs p on disk.
func isInUse(p string) bool {
	if p == "" {
		return false
	}
	k := inUseKey(p)
	inUseFiles.mu.Lock()
	defer inUseFiles.mu.Unlock()
	return inUseFiles.ref[k] > 0
}

// anyInUse reports whether any file at all is currently held by an active rip.
func anyInUse() bool {
	inUseFiles.mu.Lock()
	defer inUseFiles.mu.Unlock()
	return len(inUseFiles.ref) > 0
}

// retain registers p as in-use by this rip (one global ref + one per-rip held ref).
// No-op on a nil receiver (CLI / serial path, where there is no concurrent deleter).
func (rs *RipState) retain(p string) {
	if rs == nil || p == "" {
		return
	}
	k := inUseKey(p)
	rs.heldMu.Lock()
	if rs.held == nil {
		rs.held = make(map[string]int)
	}
	rs.held[k]++
	rs.heldMu.Unlock()
	retainInUse(k)
}

// releaseHeld drops one ref this rip holds on p (if it holds any) and reports the
// global remaining count plus whether this rip actually held it. Used by the
// mid-rip flush to decide if a delivered file can be unlinked yet.
func (rs *RipState) releaseHeld(p string) (remaining int, held bool) {
	if rs == nil || p == "" {
		return 0, false
	}
	k := inUseKey(p)
	rs.heldMu.Lock()
	if rs.held[k] > 0 {
		rs.held[k]--
		if rs.held[k] == 0 {
			delete(rs.held, k)
		}
		held = true
	}
	rs.heldMu.Unlock()
	if held {
		remaining = releaseInUse(k)
	}
	return
}

// releaseHeldAndRemove atomically drops this rip's ref on p and unlinks p if no
// other active rip still holds a ref on it.
func (rs *RipState) releaseHeldAndRemove(p string) bool {
	if p == "" {
		return false
	}
	if rs == nil {
		return releaseAndRemoveInUse(p)
	}
	k := inUseKey(p)
	rs.heldMu.Lock()
	held := false
	if rs.held[k] > 0 {
		rs.held[k]--
		if rs.held[k] == 0 {
			delete(rs.held, k)
		}
		held = true
	}
	rs.heldMu.Unlock()
	if held {
		return releaseAndRemoveInUse(p)
	}
	inUseFiles.mu.Lock()
	defer inUseFiles.mu.Unlock()
	if inUseFiles.ref[k] > 0 {
		return false
	}
	return os.Remove(p) == nil
}

// releaseAllHeld drops every ref this rip still holds. Deferred by runDownload so a
// rip's files become eligible for cleanup the moment its delivery finishes — and
// not a moment sooner. Idempotent.
func (rs *RipState) releaseAllHeld() {
	if rs == nil {
		return
	}
	rs.heldMu.Lock()
	paths := make([]string, 0, len(rs.held))
	for p, n := range rs.held {
		for i := 0; i < n; i++ {
			paths = append(paths, p)
		}
	}
	rs.held = make(map[string]int)
	rs.heldMu.Unlock()
	for _, p := range paths {
		releaseInUse(p)
	}
}

type ripStateKey struct{}

// withRipState returns a child ctx carrying rs. A nil rs returns ctx unchanged.
func withRipState(ctx context.Context, rs *RipState) context.Context {
	if rs == nil {
		return ctx
	}
	return context.WithValue(ctx, ripStateKey{}, rs)
}

// ripStateFrom returns the RipState carried by ctx, or nil if none. A nil ctx is
// tolerated. Callers use the *RipState helper methods, which themselves fall back
// to package globals on a nil receiver, so call sites need not branch.
func ripStateFrom(ctx context.Context) *RipState {
	if ctx == nil {
		return nil
	}
	rs, _ := ctx.Value(ripStateKey{}).(*RipState)
	return rs
}

// --- mode flags -----------------------------------------------------------
// On a nil receiver these read the package globals so CLI / flag-off behavior
// is unchanged.

func (rs *RipState) atmos() bool {
	return rs != nil && rs.Atmos
}

func (rs *RipState) aac() bool {
	return rs != nil && rs.AAC
}

func (rs *RipState) selectMode() bool {
	return rs != nil && rs.Select
}

func (rs *RipState) song() bool {
	return rs != nil && rs.Song
}

func (rs *RipState) noCache() bool {
	return rs != nil && rs.NoCache
}

func (rs *RipState) targetAudio() string {
	if rs == nil {
		return ""
	}
	return rs.TargetAudio
}

func (rs *RipState) useWebPlayback() bool {
	return rs != nil && rs.UseWebPlayback
}

func (rs *RipState) isRedBook() bool {
	if rs == nil || rs.Atmos || rs.AAC {
		return false
	}
	if rs.ForceRedBook {
		return true
	}
	if rs.TargetAudio != "" {
		return false
	}
	return rs.Prefs != nil && rs.Prefs.Quality == "redbook"
}

// cacheQualityTier returns the quality tier key ("redbook", "hires", or "")
// used to isolate Telegram file_id cache entries for lossless formats.
func (rs *RipState) cacheQualityTier() string {
	if rs == nil || rs.Atmos || rs.AAC || rs.TargetAudio != "" {
		return ""
	}
	if rs.ForceRedBook {
		return "redbook"
	}
	if rs.Prefs != nil && (rs.Prefs.Quality == "redbook" || rs.Prefs.Quality == "hires") {
		return rs.Prefs.Quality
	}
	return ""
}

// --- counter --------------------------------------------------------------
// ctr returns the counter to mutate: the per-rip one, or the package global on a
// nil receiver. The returned pointer is stable for the rip's lifetime.

func (rs *RipState) ctr() *structs.Counter {
	if rs == nil {
		return &structs.Counter{}
	}
	return &rs.Counter
}

// --- per-rip config copy ---------------------------------------------------
// ripConfig returns a per-rip copy of the global Config with this rip's
// conversion overrides AND the issuing user's saved profile overlaid, so
// concurrent rips with different output formats / profiles never clobber a
// shared Config. On a nil receiver it returns the global Config unchanged (the
// CLI/flag-off path already mutates the global in place), so behavior there is
// byte-identical to before.
func (rs *RipState) ripConfig() structs.ConfigSet {
	if rs == nil {
		return Config
	}
	cfg := Config
	cfg.ConvertAfterDownload = rs.ConvertAfterDownload
	cfg.ConvertFormat = rs.ConvertFormat
	cfg.ConvertKeepOriginal = rs.ConvertKeepOriginal
	cfg.ConvertSkipLossyToLossless = rs.ConvertSkipLossyToLossless
	applyPrefsToConfig(&cfg, rs.Prefs)
	return cfg
}

// lyricStripTimestamps reports whether the saved profile asks for a "static"
// (plain, un-timed) .lrc — synced lyrics are fetched then timestamps are stripped
// on write. Used by ripTrack; false on a nil receiver / no profile.
func (rs *RipState) lyricStripTimestamps() bool {
	return rs != nil && rs.Prefs != nil && rs.Prefs.LyricMode == "static"
}

// applyPrefsToConfig overlays a user's saved profile onto a per-rip Config copy.
// Every field is "unset" at its zero value and an unset field is left at the
// global default, so a user with no (or a partial) profile sees unchanged
// behavior. p may be nil. Codec/delivery are NOT applied here — codec flows
// through rs.Atmos/rs.AAC + the delivery format seeded at command entry, and the
// delivery target is honored by promptTransferMode.
func applyPrefsToConfig(cfg *structs.ConfigSet, p *UserPrefs) {
	if p == nil {
		return
	}

	// Lyrics mode controls embed + timestamp stripping. SaveLrcFile stays at the
	// global config default (Telegram does not deliver .lrc sidecars); "off"
	// disables both saving and embedding. Legacy "word" maps to line-synced since
	// ripTrack fetches from LRCLIB/NetEase rather than Apple syllable lyrics.
	switch p.LyricMode {
	case "off":
		cfg.SaveLrcFile = false
		cfg.EmbedLrc = false
	case "synced", "static", "word":
		cfg.LrcType = "lyrics"
	}
	if p.LyricProvider != "" {
		cfg.LyricsProvider = p.LyricProvider
	}
	if p.EmbedLrc != nil && p.LyricMode != "off" {
		cfg.EmbedLrc = *p.EmbedLrc
	}
	if p.EmbedCover != nil {
		cfg.EmbedCover = *p.EmbedCover
	}
	if p.AnimatedArt != nil {
		cfg.SaveAnimatedArtwork = *p.AnimatedArt
	}

	// Quality tier caps the lossless stream: Red Book = 16-bit/44.1kHz, Hi-Res =
	// 24-bit up to 192kHz. AlacMax is a sample-rate cap (Hz); AlacMaxBitDepth
	// caps bit depth. AtmosMax is intentionally left decoupled from this setting.
	switch p.Quality {
	case "redbook":
		cfg.AlacMax = 44100
		cfg.AlacMaxBitDepth = 16
	case "hires":
		cfg.AlacMax = 192000
		cfg.AlacMaxBitDepth = 24
	}

	if p.AacType != "" {
		cfg.AacType = p.AacType
	}
	if p.CoverFormat != "" {
		cfg.CoverFormat = p.CoverFormat
	}
	if p.CoverSize != "" {
		cfg.CoverSize = p.CoverSize
	}
	if p.Language != "" {
		cfg.Language = p.Language
	}
	if p.MVMax != 0 {
		cfg.MVMax = p.MVMax
	}
	// Apple Digital Master tag: a saved "off" clears the filename tag; "on" keeps
	// whatever the global default tag is (or a sensible default if unset).
	if p.AppleMaster != nil {
		if *p.AppleMaster {
			if cfg.AppleMasterChoice == "" {
				cfg.AppleMasterChoice = "[M]"
			}
		} else {
			cfg.AppleMasterChoice = ""
		}
	}
}

// --- wrapper budget + track accounting -------------------------------------

var managerCapacity atomic.Int64

func setWrapperCapacity(n int) {
	if n < 1 {
		n = 1
	}
	managerCapacity.Store(int64(n))
}

// poolSize returns the account capacity reported by wrapper-manager (>= 1).
// The historical name remains because it is used throughout the scheduler.
func poolSize() int {
	n := int(managerCapacity.Load())
	if n < 1 {
		return 1
	}
	return n
}

// wrapperBudget returns the max wrapper clients this rip may hold concurrently.
// A nil receiver, an unset budget, or one exceeding the pool size all mean "full
// pool" — so the CLI / flag-off path and the head both get every client, exactly
// as before. Only a borrower carries a smaller positive budget.
func (rs *RipState) wrapperBudget() int {
	n := poolSize()
	if rs == nil || rs.WrapperBudget <= 0 || rs.WrapperBudget > n {
		return n
	}
	return rs.WrapperBudget
}

// planTracks records the rip's full planned track count (call once, before the
// download loop). trackDone records one track finishing (success or failure).
// Both are no-ops on a nil receiver (CLI / flag-off), where the scheduler never
// reads the counts.
func (rs *RipState) planTracks(n int) {
	if rs == nil || n <= 0 || rs.plannedTracksFixed.Load() {
		return
	}
	total := int(rs.totalTracks.Add(int64(n)))
	rs.notifyTotalPlanned(total)
}

// setPlannedTracks fixes the rip's total planned track count up front (e.g. a
// discography sum from catalog TrackCount) so subsequent per-album planTracks
// calls do not double-count.
func (rs *RipState) setPlannedTracks(n int) {
	if rs == nil || n <= 0 {
		return
	}
	rs.totalTracks.Store(int64(n))
	rs.plannedTracksFixed.Store(true)
	rs.notifyTotalPlanned(n)
}

func (rs *RipState) setSkipIDs(trackIDs, albumIDs map[string]bool) {
	if rs == nil {
		return
	}
	rs.skipMu.Lock()
	rs.skipTrackIDs = trackIDs
	rs.skipAlbumIDs = albumIDs
	rs.skipMu.Unlock()
}

func (rs *RipState) shouldSkipTrack(trackID string) bool {
	if rs == nil || trackID == "" {
		return false
	}
	rs.skipMu.RLock()
	skip := rs.skipTrackIDs[trackID]
	rs.skipMu.RUnlock()
	if skip {
		rs.skippedTracks.Add(1)
	}
	return skip
}

func (rs *RipState) skippedCount() int {
	if rs == nil {
		return 0
	}
	return int(rs.skippedTracks.Load())
}

func (rs *RipState) shouldSkipAlbum(albumID string) bool {
	if rs == nil || albumID == "" {
		return false
	}
	rs.skipMu.RLock()
	skip := rs.skipAlbumIDs[albumID]
	rs.skipMu.RUnlock()
	return skip
}

func (rs *RipState) setAlbumDoneHook(fn func(albumID string)) {
	if rs == nil {
		return
	}
	rs.skipMu.Lock()
	rs.onAlbumDone = fn
	rs.skipMu.Unlock()
}

func (rs *RipState) notifyAlbumDone(albumID string) {
	if rs == nil || albumID == "" {
		return
	}
	rs.skipMu.RLock()
	fn := rs.onAlbumDone
	rs.skipMu.RUnlock()
	if fn != nil {
		fn(albumID)
	}
}

func (rs *RipState) setTotalPlannedHook(fn func(total int)) {
	if rs == nil {
		return
	}
	rs.skipMu.Lock()
	rs.onTotalPlanned = fn
	rs.skipMu.Unlock()
}

func (rs *RipState) notifyTotalPlanned(total int) {
	if rs == nil || total <= 0 {
		return
	}
	rs.skipMu.RLock()
	fn := rs.onTotalPlanned
	rs.skipMu.RUnlock()
	if fn != nil {
		fn(total)
	}
}

func (rs *RipState) setCollectionTitle(title string) {
	if rs == nil {
		return
	}
	rs.streamMu.Lock()
	rs.collectionTitle = strings.TrimSpace(title)
	rs.streamMu.Unlock()
}

func (rs *RipState) getCollectionTitle() string {
	if rs == nil {
		return ""
	}
	rs.streamMu.Lock()
	defer rs.streamMu.Unlock()
	return rs.collectionTitle
}

func (rs *RipState) plannedTrackTotal() int {
	if rs == nil {
		return 0
	}
	return int(rs.totalTracks.Load())
}

func (rs *RipState) trackDone() {
	if rs == nil {
		return
	}
	rs.doneTracks.Add(1)
}

// remainingTracks reports planned-but-not-yet-finished tracks (album tracks left
// to download). The scheduler uses it for the head's lend-eligibility threshold.
// Zero on a nil receiver.
func (rs *RipState) remainingTracks() int {
	if rs == nil {
		return 0
	}
	r := rs.totalTracks.Load() - rs.doneTracks.Load()
	if r < 0 {
		return 0
	}
	return int(r)
}

// --- progress factory ------------------------------------------------------

func (rs *RipState) setProgressFactory(f func(track *task.Track) apputils.ProgressFunc) {
	if rs == nil {
		return
	}
	rs.progressMu.Lock()
	rs.progressFactory = f
	rs.progressMu.Unlock()
}

func (rs *RipState) progress(track *task.Track) apputils.ProgressFunc {
	if rs == nil {
		return nil
	}
	rs.progressMu.RLock()
	f := rs.progressFactory
	rs.progressMu.RUnlock()
	if f == nil {
		return nil
	}
	return f(track)
}

// --- okDict ---------------------------------------------------------------

func (rs *RipState) markDone(preID string, taskNum int) {
	if rs == nil {
		return
	}
	rs.okDictMu.Lock()
	set := rs.okDict[preID]
	if set == nil {
		set = make(map[int]struct{})
		rs.okDict[preID] = set
	}
	set[taskNum] = struct{}{}
	rs.okDictMu.Unlock()
}

func (rs *RipState) isDone(preID string, taskNum int) bool {
	if rs == nil {
		return false
	}
	rs.okDictMu.Lock()
	_, ok := rs.okDict[preID][taskNum]
	rs.okDictMu.Unlock()
	return ok
}

func (rs *RipState) readCoverCached(path string) ([]byte, error) {
	if path == "" {
		return nil, os.ErrNotExist
	}
	if rs == nil {
		return os.ReadFile(path)
	}
	rs.coverCacheMu.Lock()
	if data, ok := rs.coverCache[path]; ok {
		rs.coverCacheMu.Unlock()
		return data, nil
	}
	rs.coverCacheMu.Unlock()

	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	rs.coverCacheMu.Lock()
	if rs.coverCache == nil {
		rs.coverCache = make(map[string][]byte)
	}
	rs.coverCache[path] = data
	rs.coverCacheMu.Unlock()
	return data, nil
}

func (rs *RipState) getProbedSpec(path string) (string, int, int, bool) {
	if rs == nil || path == "" {
		return "", 0, 0, false
	}
	rs.probeCacheMu.Lock()
	spec, ok := rs.probeCache[path]
	rs.probeCacheMu.Unlock()
	return spec.codec, spec.sampleRate, spec.bitDepth, ok
}

func (rs *RipState) setProbedSpec(path, codec string, sampleRate, bitDepth int) {
	if rs == nil || path == "" || codec == "" {
		return
	}
	rs.probeCacheMu.Lock()
	if rs.probeCache == nil {
		rs.probeCache = make(map[string]probedAudioSpec)
	}
	rs.probeCache[path] = probedAudioSpec{
		codec:      codec,
		sampleRate: sampleRate,
		bitDepth:   bitDepth,
	}
	rs.probeCacheMu.Unlock()
}

func (rs *RipState) invalidateProbedSpec(path string) {
	if rs == nil || path == "" {
		return
	}
	rs.probeCacheMu.Lock()
	delete(rs.probeCache, path)
	rs.probeCacheMu.Unlock()
}

// A staged file may need ripping again if its dump message disappears after
// disk reclamation. Clear the old completion marks before that recovery rip.
func (rs *RipState) forgetDone(preID string) {
	if preID == "" || rs == nil {
		return
	}
	rs.okDictMu.Lock()
	delete(rs.okDict, preID)
	rs.okDictMu.Unlock()
}

// --- downloaded paths -----------------------------------------------------

func (rs *RipState) addPath(p string) {
	if rs == nil {
		return
	}
	rs.pathsMu.Lock()
	rs.paths = append(rs.paths, p)
	rs.pathsMu.Unlock()
	// Protect this file from every deleter until this rip finishes delivering it.
	rs.retain(p)
}

func (rs *RipState) snapshotPaths() []string {
	if rs == nil {
		return nil
	}
	rs.pathsMu.Lock()
	defer rs.pathsMu.Unlock()
	return append([]string{}, rs.paths...)
}

// remainderPaths returns the files not yet delivered by 1-by-1 streaming.
func (rs *RipState) remainderPaths() []string {
	if rs == nil {
		return nil
	}
	rs.pathsMu.Lock()
	defer rs.pathsMu.Unlock()
	rs.streamMu.Lock()
	defer rs.streamMu.Unlock()
	if len(rs.streamedPaths) == 0 {
		return append([]string{}, rs.paths...)
	}
	var out []string
	for _, p := range rs.paths {
		if !rs.streamedPaths[inUseKey(p)] {
			out = append(out, p)
		}
	}
	return out
}

func (rs *RipState) markReleaseDelivered() {
	if rs != nil {
		rs.releasesDone.Add(1)
	}
}

func (rs *RipState) setTrackHandler(fn func(ctx context.Context, path string) bool) {
	if rs == nil {
		return
	}
	rs.streamMu.Lock()
	rs.trackReadyFn = fn
	rs.streamMu.Unlock()
}

func (rs *RipState) hasTrackHandler() bool {
	if rs == nil {
		return false
	}
	rs.streamMu.Lock()
	ok := rs.trackReadyFn != nil
	rs.streamMu.Unlock()
	return ok
}

func (rs *RipState) markStreamedPath(path string) {
	if rs == nil || path == "" {
		return
	}
	rs.streamMu.Lock()
	if rs.streamedPaths == nil {
		rs.streamedPaths = make(map[string]bool)
	}
	rs.streamedPaths[inUseKey(path)] = true
	rs.streamMu.Unlock()
}

func (rs *RipState) streamedTracks() int {
	if rs == nil {
		return 0
	}
	rs.streamMu.Lock()
	n := rs.streamedCount
	rs.streamMu.Unlock()
	return n
}

func (rs *RipState) streamedMetaList() []AudioMeta {
	if rs == nil {
		return nil
	}
	rs.streamMu.Lock()
	out := append([]AudioMeta(nil), rs.streamedMetas...)
	rs.streamMu.Unlock()
	return out
}

func (rs *RipState) streamTrack(ctx context.Context, path string) bool {
	if rs == nil || path == "" {
		return false
	}
	rs.streamMu.Lock()
	fn := rs.trackReadyFn
	rs.streamMu.Unlock()
	if fn == nil {
		return false
	}
	meta, hasMeta := rs.getMeta(path)
	if !hasMeta {
		meta.Title = filepath.Base(path)
	}
	if meta.SizeBytes <= 0 {
		if info, err := os.Stat(path); err == nil {
			meta.SizeBytes = info.Size()
		}
	}
	ok := fn(ctx, path)
	if ok {
		rs.streamMu.Lock()
		rs.streamedCount++
		if rs.streamedPaths == nil {
			rs.streamedPaths = make(map[string]bool)
		}
		rs.streamedPaths[inUseKey(path)] = true
		rs.streamedMetas = append(rs.streamedMetas, meta)
		rs.streamMu.Unlock()
		rs.removeFlushedFiles([]string{path})
	}
	return ok
}

// removeFlushedFiles deletes delivered source files and prunes empty directories
// and prunes any album directories left empty, reclaiming the disk the whole
// feature exists for. It releases this rip's in-use ref on each file first and
// only unlinks once no *other* concurrent rip still needs the (shared, content-
// keyed) file — otherwise a rip flushing its part would delete a file another rip
// of the same album is still uploading. Best-effort: failures are ignored (the
// periodic cache cleanup is the backstop).
func (rs *RipState) removeFlushedFiles(paths []string) {
	roots := downloadSaveFolders(false)
	removedPaths := make(map[string]struct{})
	for _, p := range paths {
		if p == "" {
			continue
		}
		if rs.releaseHeldAndRemove(p) {
			removedPaths[p] = struct{}{}
		}
	}
	for p := range removedPaths {
		cleanP := filepath.Clean(p)
		pruned := false
		for _, root := range roots {
			if strings.HasPrefix(cleanP, root+string(filepath.Separator)) {
				pruneEmptyAncestors(cleanP, root)
				pruned = true
				break
			}
		}
		if !pruned {
			// os.Remove only succeeds on an already-empty dir, so this never deletes a
			// folder that still holds undelivered files.
			_ = os.Remove(filepath.Dir(cleanP))
		}
	}
}

// --- downloaded meta ------------------------------------------------------

func (rs *RipState) putMeta(path string, m AudioMeta) {
	if rs == nil {
		return
	}
	rs.metaMu.Lock()
	rs.meta[path] = m
	rs.metaMu.Unlock()
}

func (rs *RipState) getMeta(path string) (AudioMeta, bool) {
	if rs == nil {
		return AudioMeta{}, false
	}
	rs.metaMu.Lock()
	defer rs.metaMu.Unlock()
	m, ok := rs.meta[path]
	return m, ok
}

// --- failure log ----------------------------------------------------------

func (rs *RipState) recordFailure(msg string) {
	msg = strings.TrimSpace(msg)
	if msg == "" || rs == nil {
		return
	}
	rs.failMu.Lock()
	defer rs.failMu.Unlock()
	for _, e := range rs.failures {
		if e == msg {
			return
		}
	}
	rs.failures = append(rs.failures, msg)
}

func (rs *RipState) failureSummary() string {
	if rs == nil {
		return ""
	}
	rs.failMu.Lock()
	defer rs.failMu.Unlock()
	return summarizeFailures(rs.failures)
}

func (rs *RipState) hasRateLimitFailure() bool {
	if rs == nil {
		return false
	}
	rs.failMu.Lock()
	defer rs.failMu.Unlock()
	for _, msg := range rs.failures {
		if isAppleRateLimitMessage(msg) {
			return true
		}
	}
	return false
}

func isAppleRateLimitMessage(msg string) bool {
	s := strings.ToLower(strings.TrimSpace(msg))
	if s == "" {
		return false
	}
	if strings.Contains(s, "too many requests") {
		return true
	}
	for i := 0; i+3 <= len(s); i++ {
		if s[i:i+3] != "429" {
			continue
		}
		prevDigit := i > 0 && s[i-1] >= '0' && s[i-1] <= '9'
		nextDigit := i+3 < len(s) && s[i+3] >= '0' && s[i+3] <= '9'
		if prevDigit || nextDigit {
			continue
		}
		if i == 0 {
			return true
		}
		prefix := s[:i]
		if strings.HasSuffix(prefix, "status ") || strings.HasSuffix(prefix, "status: ") ||
			strings.HasSuffix(prefix, "http ") || strings.HasSuffix(prefix, ": ") {
			return true
		}
	}
	return false
}

func (rs *RipState) recordReleaseWarning(msg string) {
	msg = strings.TrimSpace(msg)
	if msg == "" || rs == nil {
		return
	}
	rs.releaseWarnMu.Lock()
	defer rs.releaseWarnMu.Unlock()
	rs.releaseWarnings = append(rs.releaseWarnings, msg)
}

func (rs *RipState) releaseWarningSummary() string {
	if rs == nil {
		return ""
	}
	rs.releaseWarnMu.Lock()
	defer rs.releaseWarnMu.Unlock()
	return summarizeFailures(rs.releaseWarnings)
}
