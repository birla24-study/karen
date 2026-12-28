package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// SongDB stores uploaded song Telegram IDs (both Bot API file_id and MTProto
// chat_id + message_id), cached documents, and transfer checkpoints in SQLite.
type SongDB struct {
	db   *sql.DB
	path string
}

func openSongDB(dbPath string) (*SongDB, error) {
	if strings.TrimSpace(dbPath) == "" {
		return nil, fmt.Errorf("empty sqlite path")
	}
	dir := filepath.Dir(dbPath)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return nil, fmt.Errorf("mkdir %s: %w", dir, err)
		}
	}
	dsn := dbPath + "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(ON)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite %s: %w", dbPath, err)
	}
	// SQLite allows a single writer at a time; capping open connections to 1
	// avoids SQLITE_BUSY lock contention across goroutines.
	db.SetMaxOpenConns(1)
	if err := db.Ping(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("ping sqlite %s: %w", dbPath, err)
	}
	s := &SongDB{db: db, path: dbPath}
	if err := s.migrate(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

func (s *SongDB) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

func (s *SongDB) migrate() error {
	const schema = `
CREATE TABLE IF NOT EXISTS songs (
	track_id      TEXT NOT NULL,
	format        TEXT NOT NULL,
	quality_tier  TEXT NOT NULL DEFAULT '',
	compressed    INTEGER NOT NULL DEFAULT 0,
	isrc          TEXT NOT NULL DEFAULT '',
	album_id      TEXT NOT NULL DEFAULT '',
	chat_id       INTEGER NOT NULL DEFAULT 0,
	message_id    INTEGER NOT NULL DEFAULT 0,
	bot_file_id   TEXT NOT NULL DEFAULT '',
	tg_doc_id     INTEGER NOT NULL DEFAULT 0,
	file_size     INTEGER NOT NULL DEFAULT 0,
	size_bytes    INTEGER NOT NULL DEFAULT 0,
	bitrate_kbps  REAL NOT NULL DEFAULT 0,
	duration_ms   INTEGER NOT NULL DEFAULT 0,
	title         TEXT NOT NULL DEFAULT '',
	performer     TEXT NOT NULL DEFAULT '',
	album_name    TEXT NOT NULL DEFAULT '',
	created_at    INTEGER NOT NULL,
	updated_at    INTEGER NOT NULL,
	PRIMARY KEY (track_id, format, quality_tier, compressed)
);
CREATE INDEX IF NOT EXISTS idx_songs_track_id ON songs(track_id);
CREATE INDEX IF NOT EXISTS idx_songs_isrc ON songs(isrc) WHERE isrc <> '';
CREATE INDEX IF NOT EXISTS idx_songs_album_id ON songs(album_id) WHERE album_id <> '';
CREATE INDEX IF NOT EXISTS idx_songs_chat_msg ON songs(chat_id, message_id) WHERE chat_id <> 0 AND message_id <> 0;

CREATE TABLE IF NOT EXISTS documents (
	doc_key    TEXT PRIMARY KEY,
	file_id    TEXT NOT NULL,
	file_size  INTEGER NOT NULL DEFAULT 0,
	updated_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS transfers (
	id            TEXT PRIMARY KEY,
	chat_id       INTEGER NOT NULL,
	reply_to_id   INTEGER NOT NULL DEFAULT 0,
	kind          TEXT NOT NULL,
	source_id     TEXT NOT NULL DEFAULT '',
	format        TEXT NOT NULL DEFAULT '',
	quality_tier  TEXT NOT NULL DEFAULT '',
	transfer_mode TEXT NOT NULL DEFAULT '',
	status        TEXT NOT NULL,
	total_tracks  INTEGER NOT NULL DEFAULT 0,
	done_tracks   INTEGER NOT NULL DEFAULT 0,
	last_error    TEXT NOT NULL DEFAULT '',
	params_json   TEXT NOT NULL DEFAULT '',
	created_at    INTEGER NOT NULL,
	updated_at    INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS transfer_items (
	transfer_id TEXT NOT NULL REFERENCES transfers(id) ON DELETE CASCADE,
	item_index  INTEGER NOT NULL,
	track_id    TEXT NOT NULL DEFAULT '',
	status      TEXT NOT NULL,
	local_path  TEXT NOT NULL DEFAULT '',
	chat_id     INTEGER NOT NULL DEFAULT 0,
	message_id  INTEGER NOT NULL DEFAULT 0,
	bot_file_id TEXT NOT NULL DEFAULT '',
	attempts    INTEGER NOT NULL DEFAULT 0,
	last_error  TEXT NOT NULL DEFAULT '',
	updated_at  INTEGER NOT NULL,
	PRIMARY KEY (transfer_id, item_index)
);

CREATE TABLE IF NOT EXISTS dry_run_messages (
	chat_id    INTEGER NOT NULL,
	message_id INTEGER NOT NULL,
	sent_at    INTEGER NOT NULL,
	PRIMARY KEY (chat_id, message_id)
);
`
	if _, err := s.db.Exec(schema); err != nil {
		return fmt.Errorf("sqlite migrate: %w", err)
	}
	if err := s.ensureColumn("transfers", "params_json", "TEXT NOT NULL DEFAULT ''"); err != nil {
		return fmt.Errorf("sqlite migrate transfers.params_json: %w", err)
	}
	return nil
}

func (s *SongDB) ensureColumn(table, column, colDef string) error {
	rows, err := s.db.Query(fmt.Sprintf("PRAGMA table_info(%s)", table))
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var (
			cid        int
			name       string
			colType    string
			notNull    int
			defaultVal sql.NullString
			pk         int
		)
		if err := rows.Scan(&cid, &name, &colType, &notNull, &defaultVal, &pk); err != nil {
			return err
		}
		if name == column {
			return nil
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	_, err = s.db.Exec(fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s %s", table, column, colDef))
	return err
}

const (
	transferStatusQueued      = "queued"
	transferStatusRunning     = "running"
	transferStatusInterrupted = "interrupted"
	transferStatusDone        = "done"
	transferStatusFailed      = "failed"
	transferStatusCancelled   = "cancelled"

	transferAlbumSentinelPrefix = "album:"
)

// TransferParams holds the replay options needed to reconstruct a download job
// after a container or Codespace restart.
type TransferParams struct {
	Storefront     string `json:"storefront,omitempty"`
	Section        string `json:"section,omitempty"`
	Label          string `json:"label,omitempty"`
	ForceAAC       bool   `json:"force_aac,omitempty"`
	ForceAtmos     bool   `json:"force_atmos,omitempty"`
	ForceFlac      bool   `json:"force_flac,omitempty"`
	NoCache        bool   `json:"no_cache,omitempty"`
	TargetAudio    string `json:"target_audio,omitempty"`
	ForceRedBook   bool   `json:"force_redbook,omitempty"`
	UseWebPlayback bool   `json:"use_web_playback,omitempty"`
	Single         bool   `json:"single,omitempty"`
	SkipDeluxe     bool   `json:"skip_deluxe,omitempty"`
}

// TransferRecord mirrors a row in the SQLite transfers table.
type TransferRecord struct {
	ID           string
	ChatID       int64
	ReplyToID    int
	Kind         string
	SourceID     string
	Format       string
	QualityTier  string
	TransferMode string
	Status       string
	TotalTracks  int
	DoneTracks   int
	LastError    string
	Params       TransferParams
	CreatedAt    time.Time
	UpdatedAt    time.Time
}

func (s *SongDB) CreateTransfer(rec TransferRecord) error {
	if s == nil || s.db == nil || rec.ID == "" {
		return nil
	}
	paramsBytes, err := json.Marshal(rec.Params)
	if err != nil {
		return err
	}
	now := time.Now().Unix()
	if !rec.CreatedAt.IsZero() {
		now = rec.CreatedAt.Unix()
	}
	updated := now
	if !rec.UpdatedAt.IsZero() {
		updated = rec.UpdatedAt.Unix()
	}
	status := rec.Status
	if status == "" {
		status = transferStatusQueued
	}
	_, err = s.db.Exec(`
		INSERT INTO transfers (
			id, chat_id, reply_to_id, kind, source_id, format, quality_tier,
			transfer_mode, status, total_tracks, done_tracks, last_error,
			params_json, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			chat_id       = excluded.chat_id,
			reply_to_id   = excluded.reply_to_id,
			kind          = excluded.kind,
			source_id     = excluded.source_id,
			format        = excluded.format,
			quality_tier  = excluded.quality_tier,
			transfer_mode = excluded.transfer_mode,
			status        = excluded.status,
			last_error    = excluded.last_error,
			params_json   = excluded.params_json,
			updated_at    = excluded.updated_at`,
		rec.ID, rec.ChatID, rec.ReplyToID, rec.Kind, rec.SourceID,
		rec.Format, rec.QualityTier, rec.TransferMode, status,
		rec.TotalTracks, rec.DoneTracks, rec.LastError,
		string(paramsBytes), now, updated,
	)
	return err
}

func (s *SongDB) SetTransferStatus(id, status, lastError string) error {
	if s == nil || s.db == nil || id == "" {
		return nil
	}
	_, err := s.db.Exec(
		`UPDATE transfers SET status = ?, last_error = ?, updated_at = ? WHERE id = ?`,
		status, lastError, time.Now().Unix(), id,
	)
	return err
}

// TransitionTransferStatus atomically updates status only if the row currently
// matches one of fromStatuses, preventing duplicate concurrent resumes.
func (s *SongDB) TransitionTransferStatus(id string, fromStatuses []string, toStatus string) (bool, error) {
	if s == nil || s.db == nil || id == "" || len(fromStatuses) == 0 {
		return false, nil
	}
	placeholders := make([]string, len(fromStatuses))
	args := make([]any, 0, len(fromStatuses)+3)
	args = append(args, toStatus, time.Now().Unix(), id)
	for i, st := range fromStatuses {
		placeholders[i] = "?"
		args = append(args, st)
	}
	q := fmt.Sprintf(
		`UPDATE transfers SET status = ?, last_error = '', updated_at = ? WHERE id = ? AND status IN (%s)`,
		strings.Join(placeholders, ", "),
	)
	res, err := s.db.Exec(q, args...)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

func (s *SongDB) SetTransferTotal(id string, total int) error {
	if s == nil || s.db == nil || id == "" || total <= 0 {
		return nil
	}
	_, err := s.db.Exec(
		`UPDATE transfers SET total_tracks = ?, updated_at = ? WHERE id = ?`,
		total, time.Now().Unix(), id,
	)
	return err
}

// MarkTransferItemDone records a completed track (or "album:<id>" sentinel)
// and refreshes transfers.done_tracks with the count of completed non-sentinel items.
func (s *SongDB) MarkTransferItemDone(transferID, trackID string, chatID int64, messageID int) error {
	if s == nil || s.db == nil || transferID == "" || trackID == "" {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	now := time.Now().Unix()
	var existingIdx int
	err = tx.QueryRow(
		`SELECT item_index FROM transfer_items WHERE transfer_id = ? AND track_id = ? LIMIT 1`,
		transferID, trackID,
	).Scan(&existingIdx)
	if errors.Is(err, sql.ErrNoRows) {
		var maxIdx int
		if err := tx.QueryRow(
			`SELECT COALESCE(MAX(item_index), 0) FROM transfer_items WHERE transfer_id = ?`,
			transferID,
		).Scan(&maxIdx); err != nil {
			return err
		}
		_, err = tx.Exec(`
			INSERT INTO transfer_items (
				transfer_id, item_index, track_id, status, chat_id, message_id, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			transferID, maxIdx+1, trackID, transferStatusDone, chatID, messageID, now,
		)
		if err != nil {
			return err
		}
	} else if err != nil {
		return err
	} else {
		_, err = tx.Exec(`
			UPDATE transfer_items
			SET status = ?, chat_id = CASE WHEN ? <> 0 THEN ? ELSE chat_id END,
			    message_id = CASE WHEN ? > 0 THEN ? ELSE message_id END,
			    updated_at = ?
			WHERE transfer_id = ? AND item_index = ?`,
			transferStatusDone, chatID, chatID, messageID, messageID, now, transferID, existingIdx,
		)
		if err != nil {
			return err
		}
	}

	if !strings.HasPrefix(trackID, transferAlbumSentinelPrefix) {
		var doneCount int
		if err := tx.QueryRow(
			`SELECT COUNT(*) FROM transfer_items WHERE transfer_id = ? AND status = ? AND track_id NOT LIKE 'album:%'`,
			transferID, transferStatusDone,
		).Scan(&doneCount); err != nil {
			return err
		}
		if _, err := tx.Exec(
			`UPDATE transfers SET done_tracks = ?, updated_at = ? WHERE id = ?`,
			doneCount, now, transferID,
		); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ListDoneTransferItemIDs returns the completed track IDs and album IDs (stored
// with the "album:" prefix) recorded for transferID.
func (s *SongDB) ListDoneTransferItemIDs(transferID string) (map[string]bool, map[string]bool, error) {
	trackIDs := make(map[string]bool)
	albumIDs := make(map[string]bool)
	if s == nil || s.db == nil || transferID == "" {
		return trackIDs, albumIDs, nil
	}
	rows, err := s.db.Query(
		`SELECT track_id FROM transfer_items WHERE transfer_id = ? AND status = ?`,
		transferID, transferStatusDone,
	)
	if err != nil {
		return trackIDs, albumIDs, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			continue
		}
		if id == "" {
			continue
		}
		if strings.HasPrefix(id, transferAlbumSentinelPrefix) {
			albID := strings.TrimPrefix(id, transferAlbumSentinelPrefix)
			if albID != "" {
				albumIDs[albID] = true
			}
		} else {
			trackIDs[id] = true
		}
	}
	return trackIDs, albumIDs, rows.Err()
}

func scanTransferRecord(scanner interface{ Scan(dest ...any) error }) (TransferRecord, error) {
	var rec TransferRecord
	var paramsJSON string
	var createdUnix, updatedUnix int64
	if err := scanner.Scan(
		&rec.ID, &rec.ChatID, &rec.ReplyToID, &rec.Kind, &rec.SourceID,
		&rec.Format, &rec.QualityTier, &rec.TransferMode, &rec.Status,
		&rec.TotalTracks, &rec.DoneTracks, &rec.LastError,
		&paramsJSON, &createdUnix, &updatedUnix,
	); err != nil {
		return TransferRecord{}, err
	}
	if paramsJSON != "" {
		_ = json.Unmarshal([]byte(paramsJSON), &rec.Params)
	}
	if createdUnix > 0 {
		rec.CreatedAt = time.Unix(createdUnix, 0)
	}
	if updatedUnix > 0 {
		rec.UpdatedAt = time.Unix(updatedUnix, 0)
	}
	return rec, nil
}

func (s *SongDB) GetTransfer(id string) (TransferRecord, bool) {
	if s == nil || s.db == nil || id == "" {
		return TransferRecord{}, false
	}
	row := s.db.QueryRow(`
		SELECT id, chat_id, reply_to_id, kind, source_id, format, quality_tier,
		       transfer_mode, status, total_tracks, done_tracks, last_error,
		       params_json, created_at, updated_at
		FROM transfers WHERE id = ?`, id)
	rec, err := scanTransferRecord(row)
	if err != nil {
		return TransferRecord{}, false
	}
	return rec, true
}

func (s *SongDB) ListResumableTransfers() ([]TransferRecord, error) {
	if s == nil || s.db == nil {
		return nil, nil
	}
	rows, err := s.db.Query(`
		SELECT id, chat_id, reply_to_id, kind, source_id, format, quality_tier,
		       transfer_mode, status, total_tracks, done_tracks, last_error,
		       params_json, created_at, updated_at
		FROM transfers
		WHERE status IN (?, ?)
		ORDER BY updated_at DESC, created_at DESC`,
		transferStatusInterrupted, transferStatusQueued,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TransferRecord
	for rows.Next() {
		rec, err := scanTransferRecord(rows)
		if err != nil {
			continue
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

// MarkInFlightTransfersInterrupted flips any transfers left in running/queued
// state from a previous process lifetime to interrupted on boot.
func (s *SongDB) MarkInFlightTransfersInterrupted() (int64, error) {
	if s == nil || s.db == nil {
		return 0, nil
	}
	res, err := s.db.Exec(
		`UPDATE transfers SET status = ?, updated_at = ? WHERE status IN (?, ?)`,
		transferStatusInterrupted, time.Now().Unix(), transferStatusRunning, transferStatusQueued,
	)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func (s *SongDB) DeleteTransfer(id string) error {
	if s == nil || s.db == nil || id == "" {
		return nil
	}
	_, err := s.db.Exec(`DELETE FROM transfers WHERE id = ?`, id)
	return err
}

func (s *SongDB) DeleteResumableTransfers() (int64, error) {
	if s == nil || s.db == nil {
		return 0, nil
	}
	res, err := s.db.Exec(
		`DELETE FROM transfers WHERE status IN (?, ?)`,
		transferStatusInterrupted, transferStatusQueued,
	)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func boolToInt(v bool) int {
	if v {
		return 1
	}
	return 0
}

func normalizeSongKey(format, tier string) (string, string) {
	normalized := normalizeTelegramFormat(format)
	if normalized == "" {
		normalized = telegramFormatFlac
	}
	if normalized != telegramFormatAlac && normalized != telegramFormatFlac {
		tier = ""
	} else if tier != "redbook" && tier != "hires" {
		tier = ""
	}
	return normalized, tier
}

func (s *SongDB) UpsertSong(trackID string, entry CachedAudio) error {
	if s == nil || s.db == nil || trackID == "" {
		return nil
	}
	if entry.FileID == "" && (entry.ChatID == 0 || entry.MessageID <= 0) {
		return nil
	}
	format, tier := normalizeSongKey(entry.Format, entry.QualityTier)
	now := time.Now().Unix()
	if !entry.UpdatedAt.IsZero() {
		now = entry.UpdatedAt.Unix()
	}
	const q = `
INSERT INTO songs (
	track_id, format, quality_tier, compressed,
	isrc, album_id, chat_id, message_id, bot_file_id, tg_doc_id,
	file_size, size_bytes, bitrate_kbps, duration_ms,
	title, performer, album_name, created_at, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(track_id, format, quality_tier, compressed) DO UPDATE SET
	isrc         = CASE WHEN excluded.isrc <> '' THEN excluded.isrc ELSE songs.isrc END,
	album_id     = CASE WHEN excluded.album_id <> '' THEN excluded.album_id ELSE songs.album_id END,
	chat_id      = CASE WHEN excluded.chat_id <> 0 THEN excluded.chat_id ELSE songs.chat_id END,
	message_id   = CASE WHEN excluded.message_id > 0 THEN excluded.message_id ELSE songs.message_id END,
	bot_file_id  = CASE WHEN excluded.bot_file_id <> '' THEN excluded.bot_file_id ELSE songs.bot_file_id END,
	tg_doc_id    = CASE WHEN excluded.tg_doc_id <> 0 THEN excluded.tg_doc_id ELSE songs.tg_doc_id END,
	file_size    = CASE WHEN excluded.file_size > 0 THEN excluded.file_size ELSE songs.file_size END,
	size_bytes   = CASE WHEN excluded.size_bytes > 0 THEN excluded.size_bytes ELSE songs.size_bytes END,
	bitrate_kbps = CASE WHEN excluded.bitrate_kbps > 0 THEN excluded.bitrate_kbps ELSE songs.bitrate_kbps END,
	duration_ms  = CASE WHEN excluded.duration_ms > 0 THEN excluded.duration_ms ELSE songs.duration_ms END,
	title        = CASE WHEN excluded.title <> '' THEN excluded.title ELSE songs.title END,
	performer    = CASE WHEN excluded.performer <> '' THEN excluded.performer ELSE songs.performer END,
	album_name   = CASE WHEN excluded.album_name <> '' THEN excluded.album_name ELSE songs.album_name END,
	updated_at   = excluded.updated_at;
`
	_, err := s.db.Exec(q,
		trackID, format, tier, boolToInt(entry.Compressed),
		entry.ISRC, entry.AlbumID, entry.ChatID, entry.MessageID, entry.FileID, entry.DocID,
		entry.FileSize, entry.SizeBytes, entry.BitrateKbps, entry.DurationMillis,
		entry.Title, entry.Performer, entry.AlbumName, now, now,
	)
	return err
}

func (s *SongDB) GetBestSong(trackID string, maxBytes int64, format string, tier string) (CachedAudio, bool) {
	if s == nil || s.db == nil || trackID == "" {
		return CachedAudio{}, false
	}
	var rows *sql.Rows
	var err error

	normalized := normalizeTelegramFormat(format)
	if normalized != "" {
		_, cleanTier := normalizeSongKey(normalized, tier)
		rows, err = s.db.Query(`
			SELECT format, quality_tier, compressed, isrc, album_id, chat_id, message_id,
			       bot_file_id, tg_doc_id, file_size, size_bytes, bitrate_kbps, duration_ms,
			       title, performer, album_name, updated_at
			FROM songs
			WHERE track_id = ? AND format = ? AND quality_tier = ?`,
			trackID, normalized, cleanTier,
		)
	} else {
		rows, err = s.db.Query(`
			SELECT format, quality_tier, compressed, isrc, album_id, chat_id, message_id,
			       bot_file_id, tg_doc_id, file_size, size_bytes, bitrate_kbps, duration_ms,
			       title, performer, album_name, updated_at
			FROM songs
			WHERE track_id = ?`,
			trackID,
		)
	}
	if err != nil {
		return CachedAudio{}, false
	}
	defer rows.Close()

	var best *CachedAudio
	for rows.Next() {
		var entry CachedAudio
		var compInt int
		var updatedUnix int64
		if err := rows.Scan(
			&entry.Format, &entry.QualityTier, &compInt,
			&entry.ISRC, &entry.AlbumID, &entry.ChatID, &entry.MessageID,
			&entry.FileID, &entry.DocID, &entry.FileSize, &entry.SizeBytes,
			&entry.BitrateKbps, &entry.DurationMillis,
			&entry.Title, &entry.Performer, &entry.AlbumName, &updatedUnix,
		); err != nil {
			continue
		}
		entry.Compressed = compInt != 0
		if updatedUnix > 0 {
			entry.UpdatedAt = time.Unix(updatedUnix, 0)
		}
		if entry.FileID == "" && (entry.ChatID == 0 || entry.MessageID <= 0) {
			continue
		}
		entrySize := entry.SizeBytes
		if entrySize <= 0 {
			entrySize = entry.FileSize
		}
		if maxBytes > 0 && entry.FileID != "" && entrySize > 0 && entrySize > maxBytes && entry.ChatID == 0 {
			continue
		}
		if best == nil {
			cp := entry
			best = &cp
			continue
		}
		if best.Compressed && !entry.Compressed {
			cp := entry
			best = &cp
			continue
		}
		bestSize := best.SizeBytes
		if bestSize <= 0 {
			bestSize = best.FileSize
		}
		if best.Compressed == entry.Compressed && entrySize > bestSize {
			cp := entry
			best = &cp
		}
	}
	if best == nil {
		return CachedAudio{}, false
	}
	return *best, true
}

func (s *SongDB) DeleteSong(trackID, format, tier string, compressed bool) error {
	if s == nil || s.db == nil || trackID == "" {
		return nil
	}
	cleanFmt, cleanTier := normalizeSongKey(format, tier)
	_, err := s.db.Exec(
		`DELETE FROM songs WHERE track_id = ? AND format = ? AND quality_tier = ? AND compressed = ?`,
		trackID, cleanFmt, cleanTier, boolToInt(compressed),
	)
	return err
}

func (s *SongDB) UpsertDocument(key string, entry CachedDocument) error {
	if s == nil || s.db == nil || key == "" || entry.FileID == "" {
		return nil
	}
	now := time.Now().Unix()
	if !entry.UpdatedAt.IsZero() {
		now = entry.UpdatedAt.Unix()
	}
	_, err := s.db.Exec(`
		INSERT INTO documents (doc_key, file_id, file_size, updated_at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(doc_key) DO UPDATE SET
			file_id    = excluded.file_id,
			file_size  = CASE WHEN excluded.file_size > 0 THEN excluded.file_size ELSE documents.file_size END,
			updated_at = excluded.updated_at`,
		key, entry.FileID, entry.FileSize, now,
	)
	return err
}

func (s *SongDB) GetDocument(key string) (CachedDocument, bool) {
	if s == nil || s.db == nil || key == "" {
		return CachedDocument{}, false
	}
	var entry CachedDocument
	var updatedUnix int64
	err := s.db.QueryRow(
		`SELECT file_id, file_size, updated_at FROM documents WHERE doc_key = ?`, key,
	).Scan(&entry.FileID, &entry.FileSize, &updatedUnix)
	if errors.Is(err, sql.ErrNoRows) || err != nil {
		return CachedDocument{}, false
	}
	if updatedUnix > 0 {
		entry.UpdatedAt = time.Unix(updatedUnix, 0)
	}
	return entry, entry.FileID != ""
}

func (s *SongDB) DeleteDocument(key string) error {
	if s == nil || s.db == nil || key == "" {
		return nil
	}
	_, err := s.db.Exec(`DELETE FROM documents WHERE doc_key = ?`, key)
	return err
}

func (s *SongDB) CountSongs() (int, error) {
	if s == nil || s.db == nil {
		return 0, nil
	}
	var count int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM songs`).Scan(&count)
	return count, err
}

// DBStats summarizes row counts and on-disk size for the /purge menu.
type DBStats struct {
	Songs         int64
	Docs          int64
	Transfers     int64
	TransferItems int64
	FileSize      int64
}

func (s *SongDB) Stats() (DBStats, error) {
	if s == nil || s.db == nil {
		return DBStats{}, nil
	}
	var st DBStats
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM songs`).Scan(&st.Songs); err != nil {
		return st, err
	}
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM documents`).Scan(&st.Docs); err != nil {
		return st, err
	}
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM transfers`).Scan(&st.Transfers); err != nil {
		return st, err
	}
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM transfer_items`).Scan(&st.TransferItems); err != nil {
		return st, err
	}
	if s.path != "" {
		if info, err := os.Stat(s.path); err == nil {
			st.FileSize = info.Size()
		}
		if info, err := os.Stat(s.path + "-wal"); err == nil {
			st.FileSize += info.Size()
		}
	}
	return st, nil
}

// DryRunMessage identifies a dry-run text message sent by the bot so /purge
// can remove it later (within Telegram's 48-hour deletion window).
type DryRunMessage struct {
	ChatID    int64
	MessageID int
	SentAt    time.Time
}

func (s *SongDB) RecordDryRunMessage(chatID int64, messageID int, sentAt time.Time) error {
	if s == nil || s.db == nil || chatID == 0 || messageID <= 0 {
		return nil
	}
	if sentAt.IsZero() {
		sentAt = time.Now()
	}
	_, err := s.db.Exec(
		`INSERT OR REPLACE INTO dry_run_messages (chat_id, message_id, sent_at) VALUES (?, ?, ?)`,
		chatID, messageID, sentAt.Unix(),
	)
	return err
}

func (s *SongDB) ListDryRunMessages() ([]DryRunMessage, error) {
	if s == nil || s.db == nil {
		return nil, nil
	}
	rows, err := s.db.Query(`SELECT chat_id, message_id, sent_at FROM dry_run_messages ORDER BY sent_at ASC, message_id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var msgs []DryRunMessage
	for rows.Next() {
		var m DryRunMessage
		var sentUnix int64
		if err := rows.Scan(&m.ChatID, &m.MessageID, &sentUnix); err != nil {
			continue
		}
		if sentUnix > 0 {
			m.SentAt = time.Unix(sentUnix, 0)
		}
		msgs = append(msgs, m)
	}
	return msgs, rows.Err()
}

func (s *SongDB) DeleteDryRunMessage(chatID int64, messageID int) error {
	if s == nil || s.db == nil {
		return nil
	}
	_, err := s.db.Exec(`DELETE FROM dry_run_messages WHERE chat_id = ? AND message_id = ?`, chatID, messageID)
	return err
}

func (s *SongDB) PruneDryRunMessagesBefore(cutoff time.Time) error {
	if s == nil || s.db == nil {
		return nil
	}
	_, err := s.db.Exec(`DELETE FROM dry_run_messages WHERE sent_at < ?`, cutoff.Unix())
	return err
}

// PurgeAll deletes every row from all cache and transfer tables, then compacts
// the SQLite file and truncates the WAL. Dry-run message tracking is kept so
// database and dry-run purges stay independent.
func (s *SongDB) PurgeAll() (songs, docs, transfers int64, err error) {
	if s == nil || s.db == nil {
		return 0, 0, 0, nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return 0, 0, 0, err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.Exec(`DELETE FROM transfer_items`); err != nil {
		return 0, 0, 0, err
	}
	if res, err := tx.Exec(`DELETE FROM transfers`); err != nil {
		return 0, 0, 0, err
	} else {
		transfers, _ = res.RowsAffected()
	}
	if res, err := tx.Exec(`DELETE FROM documents`); err != nil {
		return 0, 0, 0, err
	} else {
		docs, _ = res.RowsAffected()
	}
	if res, err := tx.Exec(`DELETE FROM songs`); err != nil {
		return 0, 0, 0, err
	} else {
		songs, _ = res.RowsAffected()
	}
	if err := tx.Commit(); err != nil {
		return 0, 0, 0, err
	}
	// Reclaim freed pages on disk; best-effort (VACUUM cannot run inside a tx).
	if _, verr := s.db.Exec(`VACUUM`); verr != nil {
		fmt.Printf("sqlite vacuum after purge failed: %v\n", verr)
	}
	if _, cerr := s.db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); cerr != nil {
		fmt.Printf("sqlite wal checkpoint after purge failed: %v\n", cerr)
	}
	return songs, docs, transfers, nil
}

// ImportLegacyCache imports entries from telegram-cache.json without overwriting
// any newer rows already in SQLite.
func (s *SongDB) ImportLegacyCache(items map[string]CachedAudio, docs map[string]CachedDocument) (int, int, error) {
	if s == nil || s.db == nil || (len(items) == 0 && len(docs) == 0) {
		return 0, 0, nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return 0, 0, err
	}
	defer func() { _ = tx.Rollback() }()

	songStmt, err := tx.Prepare(`
		INSERT OR IGNORE INTO songs (
			track_id, format, quality_tier, compressed,
			isrc, album_id, chat_id, message_id, bot_file_id, tg_doc_id,
			file_size, size_bytes, bitrate_kbps, duration_ms,
			title, performer, album_name, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return 0, 0, err
	}
	defer songStmt.Close()

	docStmt, err := tx.Prepare(`
		INSERT OR IGNORE INTO documents (doc_key, file_id, file_size, updated_at)
		VALUES (?, ?, ?, ?)`)
	if err != nil {
		return 0, 0, err
	}
	defer docStmt.Close()

	importedSongs := 0
	now := time.Now().Unix()
	for key, entry := range items {
		parts := strings.Split(key, "|")
		if len(parts) == 0 || parts[0] == "" {
			continue
		}
		trackID := parts[0]
		if entry.FileID == "" && (entry.ChatID == 0 || entry.MessageID <= 0) {
			continue
		}
		fmtVal, tierVal := normalizeSongKey(entry.Format, entry.QualityTier)
		ts := now
		if !entry.UpdatedAt.IsZero() {
			ts = entry.UpdatedAt.Unix()
		}
		res, err := songStmt.Exec(
			trackID, fmtVal, tierVal, boolToInt(entry.Compressed),
			entry.ISRC, entry.AlbumID, entry.ChatID, entry.MessageID, entry.FileID, entry.DocID,
			entry.FileSize, entry.SizeBytes, entry.BitrateKbps, entry.DurationMillis,
			entry.Title, entry.Performer, entry.AlbumName, ts, ts,
		)
		if err == nil {
			if n, _ := res.RowsAffected(); n > 0 {
				importedSongs++
			}
		}
	}

	importedDocs := 0
	for key, entry := range docs {
		if key == "" || entry.FileID == "" {
			continue
		}
		ts := now
		if !entry.UpdatedAt.IsZero() {
			ts = entry.UpdatedAt.Unix()
		}
		res, err := docStmt.Exec(key, entry.FileID, entry.FileSize, ts)
		if err == nil {
			if n, _ := res.RowsAffected(); n > 0 {
				importedDocs++
			}
		}
	}

	if err := tx.Commit(); err != nil {
		return 0, 0, err
	}
	return importedSongs, importedDocs, nil
}
