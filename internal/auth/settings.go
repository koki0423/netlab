package auth

import (
	"database/sql"
	"errors"
	"time"

	"golang.org/x/crypto/bcrypt"
)

var ErrInvalidUserInput = errors.New("invalid username or password")
var ErrUserExists = errors.New("user already exists")
var ErrAdminNotFound = errors.New("administrator not found")

// ResetAdminPassword is for a local operator with access to the authentication database.
// The password, session revocation and audit record are committed together.
func (s *Store) ResetAdminPassword(name, password string) error {
	if !usernamePattern.MatchString(name) || len(password) < 12 || len(password) > 72 {
		return ErrInvalidUserInput
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.Exec(`UPDATE users SET password_hash=? WHERE name=? AND role='admin'`, hash, name)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrAdminNotFound
	}
	if _, err = tx.Exec(`DELETE FROM sessions WHERE user_id=(SELECT id FROM users WHERE name=?)`, name); err != nil {
		return err
	}
	if _, err = tx.Exec(`INSERT INTO audit_logs(timestamp_ms,username,action,target,outcome) VALUES(?,?,?,?,?)`, time.Now().UTC().UnixMilli(), "local-operator", "admin_password_reset", name, "success"); err != nil {
		return err
	}
	return tx.Commit()
}

// Users returns at most 1000 users, along with an indication of truncation.
func (s *Store) Users() ([]User, bool, error) {
	rows, err := s.db.Query(`SELECT name, role FROM users ORDER BY name LIMIT 1001`)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	users := make([]User, 0)
	for rows.Next() {
		var user User
		if err := rows.Scan(&user.Name, &user.Role); err != nil {
			return nil, false, err
		}
		users = append(users, user)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	truncated := len(users) > 1000
	if truncated {
		users = users[:1000]
	}
	return users, truncated, nil
}

// CreateViewerByAdmin stores the user and audit record atomically.
func (s *Store) CreateViewerByAdmin(actor, name, password string) error {
	if !usernamePattern.MatchString(name) || len(password) < 12 || len(password) > 72 {
		return ErrInvalidUserInput
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.Exec(`INSERT INTO users(name,password_hash,role) VALUES(?,?,'viewer') ON CONFLICT(name) DO NOTHING`, name, hash)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrUserExists
	}
	if _, err = tx.Exec(`INSERT INTO audit_logs(timestamp_ms,username,action,target,outcome) VALUES(?,?,?,?,?)`, time.Now().UTC().UnixMilli(), actor, "user_create", name, "success"); err != nil {
		return err
	}
	return tx.Commit()
}

// ChangePassword invalidates all sessions in the same transaction as the change.
func (s *Store) ChangePassword(name, current, next string) error {
	if len(next) < 12 || len(next) > 72 || len(current) > 72 {
		return ErrInvalidUserInput
	}
	var oldHash []byte
	if err := s.db.QueryRow(`SELECT password_hash FROM users WHERE name=?`, name).Scan(&oldHash); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrCredentials
		}
		return err
	}
	if bcrypt.CompareHashAndPassword(oldHash, []byte(current)) != nil {
		return ErrCredentials
	}
	newHash, err := bcrypt.GenerateFromPassword([]byte(next), bcrypt.DefaultCost)
	if err != nil {
		return err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.Exec(`UPDATE users SET password_hash=? WHERE name=? AND password_hash=?`, newHash, name, oldHash)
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
	if _, err = tx.Exec(`DELETE FROM sessions WHERE user_id=(SELECT id FROM users WHERE name=?)`, name); err != nil {
		return err
	}
	if _, err = tx.Exec(`INSERT INTO audit_logs(timestamp_ms,username,action,target,outcome) VALUES(?,?,?,?,?)`, time.Now().UTC().UnixMilli(), name, "password_change", name, "success"); err != nil {
		return err
	}
	return tx.Commit()
}
