// Package auth stores users and hashed session secrets in SQLite.
package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"regexp"
	"time"

	"golang.org/x/crypto/bcrypt"
	_ "modernc.org/sqlite"
)

var usernamePattern = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)
var ErrCredentials = errors.New("invalid credentials")

type Store struct{ db *sql.DB }
type User struct {
	Name     string `json:"name"`
	Role     string `json:"role"`
	csrfHash []byte
}

func Open(path string) (*Store, error) {
	if path == "" {
		return nil, errors.New("database path is required")
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0600)
	if err != nil {
		return nil, err
	}
	if err = f.Chmod(0600); err != nil {
		_ = f.Close()
		return nil, err
	}
	if err = f.Close(); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	for _, statement := range []string{"PRAGMA journal_mode=WAL", "PRAGMA foreign_keys=ON", "PRAGMA busy_timeout=5000", `CREATE TABLE IF NOT EXISTS schema_migrations (version INTEGER PRIMARY KEY)`, `CREATE TABLE IF NOT EXISTS users (id INTEGER PRIMARY KEY, name TEXT NOT NULL UNIQUE, password_hash BLOB NOT NULL, role TEXT NOT NULL CHECK (role IN ('admin','viewer')))`, `CREATE TABLE IF NOT EXISTS sessions (token_hash BLOB PRIMARY KEY, user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE, csrf_hash BLOB NOT NULL, expires_at INTEGER NOT NULL)`, `CREATE INDEX IF NOT EXISTS sessions_expiry ON sessions(expires_at)`, `CREATE TABLE IF NOT EXISTS audit_logs (id INTEGER PRIMARY KEY, timestamp_ms INTEGER NOT NULL, username TEXT NOT NULL, action TEXT NOT NULL, target TEXT NOT NULL, outcome TEXT NOT NULL)`, `INSERT OR IGNORE INTO schema_migrations(version) VALUES(1)`, `INSERT OR IGNORE INTO schema_migrations(version) VALUES(2)`} {
		if _, err = db.Exec(statement); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("initialize database: %w", err)
		}
	}
	return &Store{db: db}, nil
}
func (s *Store) Close() error { return s.db.Close() }

func (s *Store) RecordAudit(user, action, target, outcome string) error {
	_, err := s.db.Exec(`INSERT INTO audit_logs(timestamp_ms,username,action,target,outcome) VALUES(?,?,?,?,?)`, time.Now().UTC().UnixMilli(), user, action, target, outcome)
	return err
}

type AuditRecord struct {
	ID          int64  `json:"id"`
	TimestampMS int64  `json:"timestamp_ms"`
	User        string `json:"user"`
	Action      string `json:"action"`
	Target      string `json:"target"`
	Outcome     string `json:"outcome"`
}

func (s *Store) Audit(limit int) ([]AuditRecord, error) {
	if limit < 1 || limit > 100 {
		return nil, errors.New("invalid audit limit")
	}
	rows, err := s.db.Query(`SELECT id,timestamp_ms,username,action,target,outcome FROM audit_logs ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	records := make([]AuditRecord, 0, limit)
	for rows.Next() {
		var r AuditRecord
		if err = rows.Scan(&r.ID, &r.TimestampMS, &r.User, &r.Action, &r.Target, &r.Outcome); err != nil {
			return nil, err
		}
		records = append(records, r)
	}
	return records, rows.Err()
}

// InitAdmin is atomic and succeeds only when no users already exist.
func (s *Store) InitAdmin(name, password string) error {
	if !usernamePattern.MatchString(name) {
		return errors.New("username must contain 1-64 letters, digits, underscores, dots or hyphens")
	}
	if len(password) < 12 || len(password) > 72 {
		return errors.New("password must be 12-72 bytes")
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return err
	}
	result, err := s.db.Exec(`INSERT INTO users(name,password_hash,role) SELECT ?,?,'admin' WHERE NOT EXISTS (SELECT 1 FROM users)`, name, hash)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return errors.New("users already exist")
	}
	return nil
}

// CreateViewer is intended for the local CLI and requires an initialized store.
func (s *Store) CreateViewer(name, password string) error {
	if !usernamePattern.MatchString(name) {
		return errors.New("invalid username")
	}
	if len(password) < 12 || len(password) > 72 {
		return errors.New("password must be 12-72 bytes")
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return err
	}
	result, err := s.db.Exec(`INSERT INTO users(name,password_hash,role) SELECT ?,?,'viewer' WHERE EXISTS (SELECT 1 FROM users WHERE role='admin')`, name, hash)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return errors.New("initial administrator is required")
	}
	return nil
}

func randomToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}
func digest(s string) []byte { h := sha256.Sum256([]byte(s)); return h[:] }

// Login returns independently generated session and CSRF secrets.
func (s *Store) Login(name, password string) (string, string, User, error) {
	var id int64
	var hash []byte
	var u User
	err := s.db.QueryRow(`SELECT id,name,password_hash,role FROM users WHERE name=?`, name).Scan(&id, &u.Name, &hash, &u.Role)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			_ = bcrypt.CompareHashAndPassword([]byte("$2a$10$N9qo8uLOickgx2ZMRZoMyeIjZAgcfl7p92ldGxad68LJZdL17lhWy"), []byte(password))
			return "", "", User{}, ErrCredentials
		}
		return "", "", User{}, err
	}
	if bcrypt.CompareHashAndPassword(hash, []byte(password)) != nil {
		return "", "", User{}, ErrCredentials
	}
	token, err := randomToken()
	if err != nil {
		return "", "", User{}, err
	}
	csrf, err := randomToken()
	if err != nil {
		return "", "", User{}, err
	}
	err = s.createSession(id, hash, token, csrf)
	if err != nil {
		return "", "", User{}, err
	}
	return token, csrf, u, nil
}

// Reject a login that verified an old password while a reset was in progress.
func (s *Store) createSession(id int64, verifiedHash []byte, token, csrf string) error {
	result, err := s.db.Exec(`INSERT INTO sessions(token_hash,user_id,csrf_hash,expires_at) SELECT ?,id,?,? FROM users WHERE id=? AND password_hash=?`, digest(token), digest(csrf), time.Now().Add(12*time.Hour).Unix(), id, verifiedHash)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrCredentials
	}
	return nil
}
func (s *Store) Session(token string) (User, error) {
	var u User
	if len(token) != 43 {
		return u, ErrCredentials
	}
	err := s.db.QueryRow(`SELECT u.name,u.role,s.csrf_hash FROM sessions s JOIN users u ON u.id=s.user_id WHERE s.token_hash=? AND s.expires_at>?`, digest(token), time.Now().Unix()).Scan(&u.Name, &u.Role, &u.csrfHash)
	if errors.Is(err, sql.ErrNoRows) {
		return User{}, ErrCredentials
	}
	return u, err
}
func (s *Store) CheckCSRF(u User, token string) bool {
	return len(token) == 43 && subtle.ConstantTimeCompare(u.csrfHash, digest(token)) == 1
}
func (s *Store) Logout(token string) error {
	_, err := s.db.Exec(`DELETE FROM sessions WHERE token_hash=?`, digest(token))
	return err
}
