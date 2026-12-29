package hub

import (
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// ErrNotFound is returned by every lookup that addresses a single row.
var ErrNotFound = errors.New("not found")

// Server is a monitored host as the hub knows it between pushes. Everything
// below Token is last-reported metadata, refreshed on each snapshot.
type Server struct {
	ID           int64  `json:"id"`
	Name         string `json:"name"`
	Token        string `json:"token,omitempty"`
	Tag          string `json:"tag"`
	Sort         int    `json:"sort"`
	CreatedAt    int64  `json:"createdAt"`
	LastSeen     int64  `json:"lastSeen"`
	Hostname     string `json:"hostname"`
	OS           string `json:"os"`
	Arch         string `json:"arch"`
	Kernel       string `json:"kernel"`
	AgentVersion string `json:"agentVersion"`
	IPv4         string `json:"ipv4"`
	IPv6         string `json:"ipv6"`
	// UpdateTo is the agent version the operator asked this host to move to.
	// It is handed to the agent on its next push and cleared once it reports
	// having arrived, so a failed update keeps retrying rather than going quiet.
	UpdateTo string `json:"updateTo"`
	// Disabled servers stay registered but drop out of the dashboard, the
	// alerts and the history until the operator turns them back on.
	Disabled bool `json:"disabled"`
	// LastHost is the address the agent's last push was sent to, which tells
	// which of the hub's domains (direct or a CDN) it reaches the hub through.
	LastHost string `json:"lastHost"`
	// Color is the operator's accent for this server, "#rrggbb" or empty.
	Color string `json:"color"`
}

// Sample is one persisted history point; percentages are 0-100 and rates are
// bytes per second.
type Sample struct {
	TS      int64   `json:"t"`
	Cpu     float64 `json:"cpu"`
	Mem     float64 `json:"mem"`
	Swap    float64 `json:"swap"`
	Disk    float64 `json:"disk"`
	NetUp   float64 `json:"netUp"`
	NetDown float64 `json:"netDown"`
	Tcp     float64 `json:"tcp"`
	Udp     float64 `json:"udp"`
	Load1   float64 `json:"load1"`
}

// AlertEvent records a threshold crossing in either direction.
type AlertEvent struct {
	ID         int64   `json:"id"`
	ServerID   int64   `json:"serverId"`
	ServerName string  `json:"serverName"`
	Kind       string  `json:"kind"`
	State      string  `json:"state"`
	Value      float64 `json:"value"`
	TS         int64   `json:"t"`
}

// Store is the hub's SQLite persistence layer.
type Store struct {
	db *sql.DB
}

const schema = `
CREATE TABLE IF NOT EXISTS users (
  id            INTEGER PRIMARY KEY AUTOINCREMENT,
  username      TEXT NOT NULL UNIQUE,
  password_hash TEXT NOT NULL,
  created_at    INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS sessions (
  token      TEXT PRIMARY KEY,
  user_id    INTEGER NOT NULL,
  expires_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS servers (
  id            INTEGER PRIMARY KEY AUTOINCREMENT,
  name          TEXT NOT NULL,
  token         TEXT NOT NULL UNIQUE,
  tag           TEXT NOT NULL DEFAULT '',
  sort          INTEGER NOT NULL DEFAULT 0,
  created_at    INTEGER NOT NULL,
  last_seen     INTEGER NOT NULL DEFAULT 0,
  hostname      TEXT NOT NULL DEFAULT '',
  os            TEXT NOT NULL DEFAULT '',
  arch          TEXT NOT NULL DEFAULT '',
  kernel        TEXT NOT NULL DEFAULT '',
  agent_version TEXT NOT NULL DEFAULT '',
  ipv4          TEXT NOT NULL DEFAULT '',
  ipv6          TEXT NOT NULL DEFAULT '',
  update_to     TEXT NOT NULL DEFAULT '',
  notes         TEXT NOT NULL DEFAULT '',
  notes_at      INTEGER NOT NULL DEFAULT 0,
  disabled      INTEGER NOT NULL DEFAULT 0,
  last_host     TEXT NOT NULL DEFAULT '',
  color         TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS domains (
  id         INTEGER PRIMARY KEY AUTOINCREMENT,
  label      TEXT NOT NULL,
  url        TEXT NOT NULL UNIQUE,
  sort       INTEGER NOT NULL DEFAULT 0,
  created_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS peers (
  ip   TEXT PRIMARY KEY,
  name TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS samples (
  server_id INTEGER NOT NULL,
  ts        INTEGER NOT NULL,
  cpu       REAL NOT NULL DEFAULT 0,
  mem       REAL NOT NULL DEFAULT 0,
  swap      REAL NOT NULL DEFAULT 0,
  disk      REAL NOT NULL DEFAULT 0,
  net_up    REAL NOT NULL DEFAULT 0,
  net_down  REAL NOT NULL DEFAULT 0,
  tcp       REAL NOT NULL DEFAULT 0,
  udp       REAL NOT NULL DEFAULT 0,
  load1     REAL NOT NULL DEFAULT 0,
  PRIMARY KEY (server_id, ts)
);
CREATE TABLE IF NOT EXISTS settings (
  k TEXT PRIMARY KEY,
  v TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS alert_events (
  id          INTEGER PRIMARY KEY AUTOINCREMENT,
  server_id   INTEGER NOT NULL,
  server_name TEXT NOT NULL,
  kind        TEXT NOT NULL,
  state       TEXT NOT NULL,
  value       REAL NOT NULL,
  ts          INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_alert_events_ts ON alert_events(ts);
`

// OpenStore opens (and creates on first run) the hub database. A single
// connection keeps SQLite writers from ever contending; the workload is a
// handful of small writes per minute.
func OpenStore(path string) (*Store, error) {
	dsn := path + "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=synchronous(NORMAL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if err := db.Ping(); err != nil {
		return nil, err
	}
	if _, err := db.Exec(schema); err != nil {
		return nil, fmt.Errorf("create schema: %w", err)
	}
	migrate(db)
	return &Store{db: db}, nil
}

// migrate adds columns to databases created by an earlier version. CREATE TABLE
// IF NOT EXISTS leaves an existing table alone, so new columns need their own
// statement; "duplicate column" just means this one already ran.
func migrate(db *sql.DB) {
	statements := []string{
		`ALTER TABLE servers ADD COLUMN update_to TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE servers ADD COLUMN notes TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE servers ADD COLUMN notes_at INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE servers ADD COLUMN disabled INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE servers ADD COLUMN last_host TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE servers ADD COLUMN color TEXT NOT NULL DEFAULT ''`,
	}
	for _, statement := range statements {
		if _, err := db.Exec(statement); err != nil && !strings.Contains(err.Error(), "duplicate column") {
			log.Printf("migration %q: %v", statement, err)
		}
	}
}

// Close releases the database handle.
func (s *Store) Close() error { return s.db.Close() }

// BackupTo writes a consistent copy of the database to path. VACUUM INTO does
// this without blocking writers, which copying the file cannot promise while
// SQLite is mid-transaction.
func (s *Store) BackupTo(path string) error {
	_, err := s.db.Exec(`VACUUM INTO ?`, path)
	return err
}

// BackupSummary is what an uploaded file has to look like to be accepted.
type BackupSummary struct {
	Servers int
	Samples int
	Users   int
}

// InspectBackup opens a candidate file read-only and confirms it is a srvmon
// database. Restoring is destructive, so a wrong file has to be rejected before
// the live database is touched rather than after.
func InspectBackup(path string) (BackupSummary, error) {
	var summary BackupSummary

	db, err := sql.Open("sqlite", path+"?_pragma=query_only(1)")
	if err != nil {
		return summary, fmt.Errorf("not a readable database: %w", err)
	}
	defer db.Close()

	if err := db.Ping(); err != nil {
		return summary, fmt.Errorf("not a valid SQLite file: %w", err)
	}
	for _, table := range []string{"servers", "users", "settings", "samples"} {
		var name string
		err := db.QueryRow(`SELECT name FROM sqlite_master WHERE type='table' AND name=?`, table).Scan(&name)
		if err != nil {
			return summary, fmt.Errorf("this does not look like a srvmon backup: no %q table", table)
		}
	}

	_ = db.QueryRow(`SELECT count(*) FROM servers`).Scan(&summary.Servers)
	_ = db.QueryRow(`SELECT count(*) FROM samples`).Scan(&summary.Samples)
	if err := db.QueryRow(`SELECT count(*) FROM users`).Scan(&summary.Users); err != nil || summary.Users == 0 {
		return summary, fmt.Errorf("this backup has no operator accounts — restoring it would lock you out")
	}
	return summary, nil
}

const serverColumns = `id, name, token, tag, sort, created_at, last_seen,
	hostname, os, arch, kernel, agent_version, ipv4, ipv6, update_to, disabled, last_host, color`

func scanServer(row interface{ Scan(...any) error }) (*Server, error) {
	var v Server
	err := row.Scan(&v.ID, &v.Name, &v.Token, &v.Tag, &v.Sort, &v.CreatedAt, &v.LastSeen,
		&v.Hostname, &v.OS, &v.Arch, &v.Kernel, &v.AgentVersion, &v.IPv4, &v.IPv6, &v.UpdateTo, &v.Disabled, &v.LastHost, &v.Color)
	if err != nil {
		return nil, err
	}
	return &v, nil
}

// ListServers returns every server ordered by the manual sort key, then name.
func (s *Store) ListServers() ([]*Server, error) {
	rows, err := s.db.Query(`SELECT ` + serverColumns + ` FROM servers ORDER BY sort, name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []*Server
	for rows.Next() {
		v, err := scanServer(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// GetServer looks a server up by id.
func (s *Store) GetServer(id int64) (*Server, error) {
	v, err := scanServer(s.db.QueryRow(`SELECT `+serverColumns+` FROM servers WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return v, err
}

// GetServerByToken resolves the agent credential presented on push.
func (s *Store) GetServerByToken(token string) (*Server, error) {
	v, err := scanServer(s.db.QueryRow(`SELECT `+serverColumns+` FROM servers WHERE token = ?`, token))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return v, err
}

// CreateServer registers a host and mints its agent token.
func (s *Store) CreateServer(name, tag string) (*Server, error) {
	token, err := NewToken()
	if err != nil {
		return nil, err
	}
	now := time.Now().Unix()
	res, err := s.db.Exec(`INSERT INTO servers (name, token, tag, created_at) VALUES (?, ?, ?, ?)`,
		name, token, tag, now)
	if err != nil {
		return nil, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return nil, err
	}
	return s.GetServer(id)
}

// RequestAgentUpdate marks a server whose agent should move to version.
func (s *Store) RequestAgentUpdate(id int64, version string) error {
	_, err := s.db.Exec(`UPDATE servers SET update_to = ? WHERE id = ?`, version, id)
	return err
}

// Note is an operator's write-up about a server: sanitized HTML plus when it
// was last edited.
type Note struct {
	HTML      string `json:"html"`
	UpdatedAt int64  `json:"updatedAt"`
}

// GetNote reads one server's note. Notes are fetched on demand rather than
// carried in the dashboard payload, which goes to every open tab every tick.
func (s *Store) GetNote(id int64) (Note, error) {
	var note Note
	err := s.db.QueryRow(`SELECT notes, notes_at FROM servers WHERE id = ?`, id).
		Scan(&note.HTML, &note.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return note, ErrNotFound
	}
	return note, err
}

// SetNote stores an already-sanitized note.
func (s *Store) SetNote(id int64, html string) (int64, error) {
	now := time.Now().Unix()
	res, err := s.db.Exec(`UPDATE servers SET notes = ?, notes_at = ? WHERE id = ?`, html, now, id)
	if err != nil {
		return 0, err
	}
	if affected, _ := res.RowsAffected(); affected == 0 {
		return 0, ErrNotFound
	}
	return now, nil
}

// NoteHit is one server whose note matched a search.
type NoteHit struct {
	ServerID   int64  `json:"serverId"`
	ServerName string `json:"serverName"`
	Tag        string `json:"tag"`
	UpdatedAt  int64  `json:"updatedAt"`
	Excerpt    string `json:"excerpt"`
}

// NotesWithText returns every server that has a note, for searching. Matching
// happens in Go against the note's plain text: SQL LIKE over the stored HTML
// would match tag names and miss words split by formatting.
func (s *Store) NotesWithText() ([]NoteHit, map[int64]string, error) {
	rows, err := s.db.Query(`SELECT id, name, tag, notes, notes_at FROM servers
		WHERE notes <> '' ORDER BY name`)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()

	var hits []NoteHit
	bodies := map[int64]string{}
	for rows.Next() {
		var hit NoteHit
		var body string
		if err := rows.Scan(&hit.ServerID, &hit.ServerName, &hit.Tag, &body, &hit.UpdatedAt); err != nil {
			return nil, nil, err
		}
		hits = append(hits, hit)
		bodies[hit.ServerID] = body
	}
	return hits, bodies, rows.Err()
}

// ClearAgentUpdate is called once an agent reports the version it was sent to.
func (s *Store) ClearAgentUpdate(id int64) error {
	_, err := s.db.Exec(`UPDATE servers SET update_to = '' WHERE id = ?`, id)
	return err
}

// UpdateServer changes the operator-editable fields.
func (s *Store) UpdateServer(id int64, name, tag string, sort int, disabled bool, color string) error {
	_, err := s.db.Exec(`UPDATE servers SET name = ?, tag = ?, sort = ?, disabled = ?, color = ? WHERE id = ?`,
		name, tag, sort, disabled, color, id)
	return err
}

// RotateToken issues a fresh credential, immediately invalidating the old one.
func (s *Store) RotateToken(id int64) (string, error) {
	token, err := NewToken()
	if err != nil {
		return "", err
	}
	if _, err := s.db.Exec(`UPDATE servers SET token = ? WHERE id = ?`, token, id); err != nil {
		return "", err
	}
	return token, nil
}

// DeleteServer removes a server together with its history.
func (s *Store) DeleteServer(id int64) error {
	if _, err := s.db.Exec(`DELETE FROM samples WHERE server_id = ?`, id); err != nil {
		return err
	}
	_, err := s.db.Exec(`DELETE FROM servers WHERE id = ?`, id)
	return err
}

// TouchServer records the metadata carried by a snapshot plus the arrival time.
func (s *Store) TouchServer(id int64, seenAt int64, hostname, os, arch, kernel, agent, ipv4, ipv6, via string) error {
	_, err := s.db.Exec(`UPDATE servers SET last_seen = ?, hostname = ?, os = ?, arch = ?,
		kernel = ?, agent_version = ?, ipv4 = ?, ipv6 = ?, last_host = ? WHERE id = ?`,
		seenAt, hostname, os, arch, kernel, agent, ipv4, ipv6, via, id)
	return err
}

// Domain is an extra address the hub is reachable at, typically a separate
// domain proxied through a CDN, offered as an alternative install command.
type Domain struct {
	ID        int64  `json:"id"`
	Label     string `json:"label"`
	URL       string `json:"url"`
	Sort      int    `json:"sort"`
	CreatedAt int64  `json:"createdAt"`
}

// ListDomains returns the extra domains in display order.
func (s *Store) ListDomains() ([]Domain, error) {
	rows, err := s.db.Query(`SELECT id, label, url, sort, created_at FROM domains ORDER BY sort, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []Domain{}
	for rows.Next() {
		var d Domain
		if err := rows.Scan(&d.ID, &d.Label, &d.URL, &d.Sort, &d.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// GetDomain looks one extra domain up by id.
func (s *Store) GetDomain(id int64) (Domain, error) {
	var d Domain
	err := s.db.QueryRow(`SELECT id, label, url, sort, created_at FROM domains WHERE id = ?`, id).
		Scan(&d.ID, &d.Label, &d.URL, &d.Sort, &d.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return d, ErrNotFound
	}
	return d, err
}

// CreateDomain stores an already-validated address.
func (s *Store) CreateDomain(label, address string) (Domain, error) {
	res, err := s.db.Exec(`INSERT INTO domains (label, url, sort, created_at)
		VALUES (?, ?, (SELECT coalesce(max(sort), 0) + 1 FROM domains), ?)`, label, address, time.Now().Unix())
	if err != nil {
		return Domain{}, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return Domain{}, err
	}
	return s.GetDomain(id)
}

// DeleteDomain removes an extra domain; agents installed through it keep the
// address in their own config, so this only stops offering it.
func (s *Store) DeleteDomain(id int64) error {
	_, err := s.db.Exec(`DELETE FROM domains WHERE id = ?`, id)
	return err
}

// Peer is an address the operator named by hand, for tunnel ends that have no
// agent of their own.
type Peer struct {
	IP   string `json:"ip"`
	Name string `json:"name"`
}

// ListPeers returns the hand-named addresses by name.
func (s *Store) ListPeers() ([]Peer, error) {
	rows, err := s.db.Query(`SELECT ip, name FROM peers ORDER BY name, ip`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []Peer{}
	for rows.Next() {
		var p Peer
		if err := rows.Scan(&p.IP, &p.Name); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// SavePeer names an address, replacing any earlier name.
func (s *Store) SavePeer(p Peer) error {
	_, err := s.db.Exec(`INSERT INTO peers (ip, name) VALUES (?, ?)
		ON CONFLICT(ip) DO UPDATE SET name = excluded.name`, p.IP, p.Name)
	return err
}

// DeletePeer forgets a hand-given name.
func (s *Store) DeletePeer(ip string) error {
	_, err := s.db.Exec(`DELETE FROM peers WHERE ip = ?`, ip)
	return err
}

// InsertSample appends one history point, ignoring a duplicate timestamp.
func (s *Store) InsertSample(serverID int64, v Sample) error {
	_, err := s.db.Exec(`INSERT OR REPLACE INTO samples
		(server_id, ts, cpu, mem, swap, disk, net_up, net_down, tcp, udp, load1)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		serverID, v.TS, v.Cpu, v.Mem, v.Swap, v.Disk, v.NetUp, v.NetDown, v.Tcp, v.Udp, v.Load1)
	return err
}

// History averages samples into fixed-width buckets so a 7-day chart returns a
// few hundred points instead of tens of thousands.
func (s *Store) History(serverID, from int64, bucketSeconds int) ([]Sample, error) {
	if bucketSeconds <= 0 {
		bucketSeconds = 60
	}
	rows, err := s.db.Query(`SELECT (ts / ?) * ? AS bucket,
			avg(cpu), avg(mem), avg(swap), avg(disk),
			avg(net_up), avg(net_down), avg(tcp), avg(udp), avg(load1)
		FROM samples WHERE server_id = ? AND ts >= ?
		GROUP BY ts / ? ORDER BY bucket`,
		bucketSeconds, bucketSeconds, serverID, from, bucketSeconds)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []Sample{}
	for rows.Next() {
		var v Sample
		if err := rows.Scan(&v.TS, &v.Cpu, &v.Mem, &v.Swap, &v.Disk,
			&v.NetUp, &v.NetDown, &v.Tcp, &v.Udp, &v.Load1); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// PruneSamples drops history older than the cutoff.
func (s *Store) PruneSamples(before int64) (int64, error) {
	res, err := s.db.Exec(`DELETE FROM samples WHERE ts < ?`, before)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// Setting reads a stored setting, returning fallback when it was never set.
func (s *Store) Setting(key, fallback string) string {
	var v string
	if err := s.db.QueryRow(`SELECT v FROM settings WHERE k = ?`, key).Scan(&v); err != nil {
		return fallback
	}
	return v
}

// SetSetting writes one setting.
func (s *Store) SetSetting(key, value string) error {
	_, err := s.db.Exec(`INSERT INTO settings (k, v) VALUES (?, ?)
		ON CONFLICT(k) DO UPDATE SET v = excluded.v`, key, value)
	return err
}

// AddAlertEvent stores a threshold crossing for the events feed.
func (s *Store) AddAlertEvent(e AlertEvent) error {
	_, err := s.db.Exec(`INSERT INTO alert_events (server_id, server_name, kind, state, value, ts)
		VALUES (?, ?, ?, ?, ?, ?)`, e.ServerID, e.ServerName, e.Kind, e.State, e.Value, e.TS)
	return err
}

// AlertEvents returns the most recent events, newest first.
func (s *Store) AlertEvents(limit int) ([]AlertEvent, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	rows, err := s.db.Query(`SELECT id, server_id, server_name, kind, state, value, ts
		FROM alert_events ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []AlertEvent{}
	for rows.Next() {
		var e AlertEvent
		if err := rows.Scan(&e.ID, &e.ServerID, &e.ServerName, &e.Kind, &e.State, &e.Value, &e.TS); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// FiringAlerts lists, per server, the kinds of alert whose latest event is a
// firing one, i.e. that were announced and have not cleared since.
func (s *Store) FiringAlerts() (map[int64][]string, error) {
	rows, err := s.db.Query(`SELECT server_id, kind FROM alert_events
		WHERE state = 'firing' AND id IN (SELECT max(id) FROM alert_events GROUP BY server_id, kind)`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := map[int64][]string{}
	for rows.Next() {
		var id int64
		var kind string
		if err := rows.Scan(&id, &kind); err != nil {
			return nil, err
		}
		out[id] = append(out[id], kind)
	}
	return out, rows.Err()
}

// PruneAlertEvents keeps the events table from growing without bound.
func (s *Store) PruneAlertEvents(keep int) error {
	// Each server's latest event of every kind outlives the limit: FiringAlerts
	// reads it after a restart to know what was already announced.
	_, err := s.db.Exec(`DELETE FROM alert_events
		WHERE id NOT IN (SELECT id FROM alert_events ORDER BY id DESC LIMIT ?)
		AND id NOT IN (SELECT max(id) FROM alert_events GROUP BY server_id, kind)`, keep)
	return err
}

// NewToken mints a URL-safe 32-character random credential.
func NewToken() (string, error) {
	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}
