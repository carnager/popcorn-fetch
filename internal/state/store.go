package state

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite"
)

const (
	StatusDownloading = "downloading"
	StatusCopying     = "copying"
	StatusArrived     = "arrived"
	StatusFailed      = "failed"
)

// Grab tracks a single torrent grabbed for a Popcorn request or monitored episode.
type Grab struct {
	ID           int64     `json:"id"`
	RequestID    int64     `json:"requestId,omitempty"`
	Kind         string    `json:"kind"` // "movie" or "tv"
	TMDbID       int       `json:"tmdbId"`
	IMDbID       string    `json:"imdbId,omitempty"`
	TVDbID       int       `json:"tvdbId,omitempty"`
	Title        string    `json:"title"`
	Season       int       `json:"season,omitempty"`
	Episode      int       `json:"episode,omitempty"`
	LibraryID    string    `json:"libraryId,omitempty"`
	Indexer      string    `json:"indexer"`
	ReleaseTitle string    `json:"releaseTitle"`
	GUID         string    `json:"guid"`
	TorrentHash  string    `json:"torrentHash"`
	RemotePath   string    `json:"remotePath,omitempty"`
	LocalPath    string    `json:"localPath,omitempty"`
	Status       string    `json:"status"`
	Progress     int       `json:"progress"`
	Error        string    `json:"error,omitempty"`
	CreatedAt    time.Time `json:"createdAt"`
	UpdatedAt    time.Time `json:"updatedAt"`
}

// Store persists grab history and seen release GUIDs in SQLite.
type Store struct {
	db *sql.DB
}

func Open(path string) (*Store, error) {
	if path != ":memory:" {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return nil, fmt.Errorf("create state dir: %w", err)
		}
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("open sqlite %s: %w", path, err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`PRAGMA journal_mode=WAL; PRAGMA busy_timeout=5000;`); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("sqlite pragma: %w", err)
	}
	s := &Store{db: db}
	if err := s.migrate(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

func (s *Store) migrate() error {
	_, err := s.db.Exec(`
CREATE TABLE IF NOT EXISTS grabs (
	id            INTEGER PRIMARY KEY AUTOINCREMENT,
	request_id    INTEGER NOT NULL DEFAULT 0,
	kind          TEXT NOT NULL,
	tmdb_id       INTEGER NOT NULL,
	imdb_id       TEXT NOT NULL DEFAULT '',
	tvdb_id       INTEGER NOT NULL DEFAULT 0,
	title         TEXT NOT NULL,
	season        INTEGER NOT NULL DEFAULT 0,
	episode       INTEGER NOT NULL DEFAULT 0,
	library_id    TEXT NOT NULL DEFAULT '',
	indexer       TEXT NOT NULL DEFAULT '',
	release_title TEXT NOT NULL,
	guid          TEXT NOT NULL DEFAULT '',
	torrent_hash  TEXT NOT NULL,
	remote_path   TEXT NOT NULL DEFAULT '',
	local_path    TEXT NOT NULL DEFAULT '',
	status        TEXT NOT NULL,
	progress      INTEGER NOT NULL DEFAULT 0,
	error         TEXT NOT NULL DEFAULT '',
	created_at    DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
	updated_at    DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX IF NOT EXISTS idx_grabs_status ON grabs(status);
CREATE INDEX IF NOT EXISTS idx_grabs_request ON grabs(request_id, season, episode);
CREATE INDEX IF NOT EXISTS idx_grabs_media ON grabs(kind, tmdb_id, season, episode);
CREATE INDEX IF NOT EXISTS idx_grabs_hash ON grabs(torrent_hash);

CREATE TABLE IF NOT EXISTS deliveries(
 grab_id INTEGER PRIMARY KEY, notice BLOB NOT NULL, attempts INTEGER NOT NULL DEFAULT 0,
 due INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS recent_sync (
 indexer TEXT NOT NULL, kind TEXT NOT NULL, newest INTEGER NOT NULL,
 PRIMARY KEY (indexer,kind)
);
CREATE TABLE IF NOT EXISTS seen_guids (
	indexer    TEXT NOT NULL,
	guid       TEXT NOT NULL,
	outcome    TEXT NOT NULL DEFAULT 'grabbed',
	created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
	PRIMARY KEY (indexer, guid)
);
`)
	if err != nil {
		return fmt.Errorf("migrate sqlite schema: %w", err)
	}
	return nil
}

func (s *Store) CreateGrab(ctx context.Context, g *Grab) (int64, error) {
	res, err := s.db.ExecContext(ctx, `
		INSERT INTO grabs (
			request_id, kind, tmdb_id, imdb_id, tvdb_id, title, season, episode, library_id,
			indexer, release_title, guid, torrent_hash, remote_path, local_path, status, progress, error
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		g.RequestID, g.Kind, g.TMDbID, g.IMDbID, g.TVDbID, g.Title, g.Season, g.Episode, g.LibraryID,
		g.Indexer, g.ReleaseTitle, g.GUID, g.TorrentHash, g.RemotePath, g.LocalPath, g.Status, g.Progress, g.Error,
	)
	if err != nil {
		return 0, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	g.ID = id
	return id, nil
}

func (s *Store) UpdateGrab(ctx context.Context, id int64, status string, progress int, remotePath, localPath, errMsg string) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE grabs
		SET status = ?,
		    progress = ?,
		    remote_path = CASE WHEN ? != '' THEN ? ELSE remote_path END,
		    local_path  = CASE WHEN ? != '' THEN ? ELSE local_path  END,
		    error = ?,
		    updated_at = CURRENT_TIMESTAMP
		WHERE id = ?`,
		status, progress, remotePath, remotePath, localPath, localPath, errMsg, id,
	)
	return err
}

// HasActiveOrDoneGrab checks whether a request (optionally scoped to a season)
// already has an active or arrived grab so we don't double-grab.
func (s *Store) HasActiveOrDoneGrab(ctx context.Context, requestID int64, kind string, tmdbID, season, episode int) (bool, error) {
	var count int
	if requestID > 0 {
		err := s.db.QueryRowContext(ctx, `
			SELECT COUNT(1) FROM grabs
			WHERE request_id = ? AND season = ? AND episode = ?
			  AND status IN ('downloading', 'copying', 'arrived')`,
			requestID, season, episode,
		).Scan(&count)
		return count > 0, err
	}
	err := s.db.QueryRowContext(ctx, `
		SELECT COUNT(1) FROM grabs
		WHERE kind = ? AND tmdb_id = ? AND season = ? AND episode = ?
		  AND status IN ('downloading', 'copying', 'arrived')`,
		kind, tmdbID, season, episode,
	).Scan(&count)
	return count > 0, err
}

// ReattachActiveGrab finds an already-active (downloading/copying) grab for the
// same (kind, tmdb_id, season, episode) from an older/cancelled request and
// relinks it to newRequestID so re-requesting an in-flight download picks up
// its live progress instead of stalling on seen_guids.
func (s *Store) ReattachActiveGrab(ctx context.Context, newRequestID int64, kind string, tmdbID, season, episode int) (*Grab, error) {
	if newRequestID <= 0 || tmdbID <= 0 {
		return nil, nil
	}
	list, err := s.queryGrabs(ctx, `
		SELECT id, request_id, kind, tmdb_id, imdb_id, tvdb_id, title, season, episode, library_id,
		       indexer, release_title, guid, torrent_hash, remote_path, local_path, status, progress, error,
		       created_at, updated_at
		FROM grabs
		WHERE kind = ? AND tmdb_id = ? AND season = ? AND episode = ?
		  AND status IN ('downloading', 'copying')
		ORDER BY id DESC LIMIT 1`,
		kind, tmdbID, season, episode,
	)
	if err != nil || len(list) == 0 {
		return nil, err
	}
	g := list[0]
	if g.RequestID != newRequestID {
		if _, err := s.db.ExecContext(ctx, `UPDATE grabs SET request_id = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`, newRequestID, g.ID); err != nil {
			return nil, err
		}
		g.RequestID = newRequestID
	}
	return &g, nil
}

func (s *Store) ListActiveGrabs(ctx context.Context) ([]Grab, error) {
	return s.queryGrabs(ctx, `
		SELECT id, request_id, kind, tmdb_id, imdb_id, tvdb_id, title, season, episode, library_id,
		       indexer, release_title, guid, torrent_hash, remote_path, local_path, status, progress, error,
		       created_at, updated_at
		FROM grabs
		WHERE status IN ('downloading', 'copying')
		ORDER BY id ASC`)
}

func (s *Store) ListRecentGrabs(ctx context.Context, limit int) ([]Grab, error) {
	if limit <= 0 {
		limit = 50
	}
	return s.queryGrabs(ctx, `
		SELECT id, request_id, kind, tmdb_id, imdb_id, tvdb_id, title, season, episode, library_id,
		       indexer, release_title, guid, torrent_hash, remote_path, local_path, status, progress, error,
		       created_at, updated_at
		FROM grabs
		ORDER BY id DESC
		LIMIT ?`, limit)
}

func (s *Store) queryGrabs(ctx context.Context, q string, args ...any) ([]Grab, error) {
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]Grab, 0)
	for rows.Next() {
		var g Grab
		var createdStr, updatedStr string
		if err := rows.Scan(
			&g.ID, &g.RequestID, &g.Kind, &g.TMDbID, &g.IMDbID, &g.TVDbID, &g.Title, &g.Season, &g.Episode, &g.LibraryID,
			&g.Indexer, &g.ReleaseTitle, &g.GUID, &g.TorrentHash, &g.RemotePath, &g.LocalPath, &g.Status, &g.Progress, &g.Error,
			&createdStr, &updatedStr,
		); err != nil {
			return nil, err
		}
		g.CreatedAt = parseSQLiteTime(createdStr)
		g.UpdatedAt = parseSQLiteTime(updatedStr)
		out = append(out, g)
	}
	return out, rows.Err()
}

func (s *Store) MarkSeenGUID(ctx context.Context, indexer, guid, outcome string) error {
	if guid == "" {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO seen_guids(indexer, guid, outcome) VALUES (?, ?, ?)
		ON CONFLICT(indexer, guid) DO UPDATE SET outcome = excluded.outcome`,
		indexer, guid, outcome,
	)
	return err
}

func (s *Store) IsSeenGUID(ctx context.Context, indexer, guid string) (bool, error) {
	if guid == "" {
		return false, nil
	}
	var count int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(1) FROM seen_guids WHERE indexer = ? AND guid = ?`, indexer, guid).Scan(&count)
	return count > 0, err
}

func parseSQLiteTime(raw string) time.Time {
	for _, layout := range []string{time.RFC3339, "2006-01-02 15:04:05", "2006-01-02T15:04:05Z"} {
		if t, err := time.Parse(layout, raw); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

// QueueDelivery commits transfer completion and the callback together. A
// restart can replay the callback without copying the release a second time.
func (s *Store) QueueDelivery(ctx context.Context, id int64, remote, local string, notice []byte) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `UPDATE grabs SET status='arrived',progress=100,remote_path=?,local_path=?,error='',updated_at=CURRENT_TIMESTAMP WHERE id=?`, remote, local, id); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO deliveries(grab_id,notice,due) VALUES(?,?,unixepoch()+60)`, id, notice); err != nil {
		return err
	}
	return tx.Commit()
}
func (s *Store) DueDeliveries(ctx context.Context) (map[int64][]byte, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT grab_id,notice FROM deliveries WHERE due<=unixepoch() ORDER BY due LIMIT 32`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	pending := map[int64][]byte{}
	for rows.Next() {
		var id int64
		var raw []byte
		if err := rows.Scan(&id, &raw); err != nil {
			return nil, err
		}
		pending[id] = raw
	}
	return pending, rows.Err()
}
func (s *Store) FinishDelivery(ctx context.Context, id int64, ok bool) error {
	if ok {
		_, err := s.db.ExecContext(ctx, "DELETE FROM deliveries WHERE grab_id=?", id)
		return err
	}
	_, err := s.db.ExecContext(ctx, `UPDATE deliveries SET attempts=attempts+1,due=unixepoch()+(10 << min(attempts,7)) WHERE grab_id=?`, id)
	return err
}

func (s *Store) RecentSince(ctx context.Context, indexer, kind string) (int64, error) {
	var since int64
	err := s.db.QueryRowContext(ctx, "SELECT COALESCE(MAX(newest),0) FROM recent_sync WHERE indexer=? AND kind=?", indexer, kind).Scan(&since)
	return since, err
}

func (s *Store) MarkRecent(ctx context.Context, indexer, kind string, newest int64) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO recent_sync(indexer,kind,newest) VALUES(?,?,?)
 ON CONFLICT(indexer,kind) DO UPDATE SET newest=MAX(newest,excluded.newest)`, indexer, kind, newest)
	return err
}
