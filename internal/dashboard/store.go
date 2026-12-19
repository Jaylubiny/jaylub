package dashboard

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	_ "github.com/mattn/go-sqlite3"
	"golang.org/x/crypto/bcrypt"
)

// The dashboard keeps its administrators in its own database, separate from
// the website's users, so a website account never grants dashboard access.

const (
	sessionLifetime   = 12 * time.Hour
	minPasswordLength = 10
)

var (
	ErrBadCredentials = errors.New("wrong username or password")
	ErrLastAdmin      = errors.New("the last dashboard admin cannot be removed")
)

type Admin struct {
	ID        int64
	Username  string
	CreatedAt string
}

type Store struct {
	db *sql.DB

	dummyOnce sync.Once
	dummyHash []byte
}

func OpenStore(path string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0750); err != nil {
		return nil, fmt.Errorf("create dashboard database directory: %w", err)
	}
	db, err := sql.Open("sqlite3", "file:"+path+"?_foreign_keys=on&_busy_timeout=5000")
	if err != nil {
		return nil, fmt.Errorf("open dashboard database: %w", err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`
		CREATE TABLE IF NOT EXISTS dashboard_admins (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			username TEXT NOT NULL UNIQUE COLLATE NOCASE,
			password_hash TEXT NOT NULL,
			created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
		);
		CREATE TABLE IF NOT EXISTS dashboard_sessions (
			token_hash TEXT PRIMARY KEY,
			admin_id INTEGER NOT NULL,
			expires_at INTEGER NOT NULL,
			created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
			FOREIGN KEY (admin_id) REFERENCES dashboard_admins(id) ON DELETE CASCADE
		);
		CREATE TABLE IF NOT EXISTS dashboard_audit_log (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			admin TEXT NOT NULL,
			action TEXT NOT NULL,
			remote_ip TEXT NOT NULL,
			created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
		);
	`); err != nil {
		db.Close()
		return nil, fmt.Errorf("create dashboard schema: %w", err)
	}
	if err := os.Chmod(path, 0600); err != nil {
		db.Close()
		return nil, fmt.Errorf("restrict dashboard database: %w", err)
	}
	return &Store{db: db}, nil
}

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) AdminCount() (int, error) {
	var count int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM dashboard_admins`).Scan(&count)
	return count, err
}

func validateCredentials(username, password string) (string, error) {
	username = strings.TrimSpace(username)
	if username == "" || len(username) > 64 || strings.ContainsAny(username, "\r\n\t") {
		return "", errors.New("username must be 1 to 64 characters on one line")
	}
	if len([]rune(password)) < minPasswordLength {
		return "", fmt.Errorf("password must be at least %d characters", minPasswordLength)
	}
	if len(password) > 72 {
		return "", errors.New("password must be at most 72 bytes")
	}
	return username, nil
}

func (s *Store) CreateAdmin(username, password string) error {
	username, err := validateCredentials(username, password)
	if err != nil {
		return err
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return err
	}
	if _, err := s.db.Exec(`INSERT INTO dashboard_admins (username, password_hash) VALUES (?, ?)`, username, string(hash)); err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return fmt.Errorf("dashboard admin %q already exists", username)
		}
		return err
	}
	return nil
}

// CreateFirstAdmin creates an admin only while none exist, atomically.
func (s *Store) CreateFirstAdmin(username, password string) error {
	username, err := validateCredentials(username, password)
	if err != nil {
		return err
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return err
	}
	result, err := s.db.Exec(`
		INSERT INTO dashboard_admins (username, password_hash)
		SELECT ?, ? WHERE NOT EXISTS (SELECT 1 FROM dashboard_admins)
	`, username, string(hash))
	if err != nil {
		return err
	}
	if created, _ := result.RowsAffected(); created == 0 {
		return errors.New("the dashboard is already set up")
	}
	return nil
}

func (s *Store) Admins() ([]Admin, error) {
	rows, err := s.db.Query(`SELECT id, username, created_at FROM dashboard_admins ORDER BY username`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var admins []Admin
	for rows.Next() {
		var admin Admin
		if err := rows.Scan(&admin.ID, &admin.Username, &admin.CreatedAt); err != nil {
			return nil, err
		}
		admins = append(admins, admin)
	}
	return admins, rows.Err()
}

func (s *Store) RemoveAdmin(id int64) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var count int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM dashboard_admins`).Scan(&count); err != nil {
		return err
	}
	if count <= 1 {
		return ErrLastAdmin
	}
	if _, err := tx.Exec(`DELETE FROM dashboard_sessions WHERE admin_id = ?`, id); err != nil {
		return err
	}
	result, err := tx.Exec(`DELETE FROM dashboard_admins WHERE id = ?`, id)
	if err != nil {
		return err
	}
	if removed, _ := result.RowsAffected(); removed == 0 {
		return errors.New("dashboard admin does not exist")
	}
	return tx.Commit()
}

// ChangePassword checks the current password, sets the new one, and signs the
// admin out everywhere else.
func (s *Store) ChangePassword(admin Admin, current, next, keepTokenHash string) error {
	if _, err := s.verify(admin.Username, current); err != nil {
		return errors.New("current password is wrong")
	}
	if _, err := validateCredentials(admin.Username, next); err != nil {
		return err
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(next), bcrypt.DefaultCost)
	if err != nil {
		return err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE dashboard_admins SET password_hash = ? WHERE id = ?`, string(hash), admin.ID); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM dashboard_sessions WHERE admin_id = ? AND token_hash != ?`, admin.ID, keepTokenHash); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) verify(username, password string) (Admin, error) {
	var admin Admin
	var hash string
	err := s.db.QueryRow(`SELECT id, username, created_at, password_hash FROM dashboard_admins WHERE username = ?`,
		strings.TrimSpace(username)).Scan(&admin.ID, &admin.Username, &admin.CreatedAt, &hash)
	if errors.Is(err, sql.ErrNoRows) {
		// Spend the same time as a real check so usernames can't be probed.
		s.dummyOnce.Do(func() {
			s.dummyHash, _ = bcrypt.GenerateFromPassword([]byte("not a real password"), bcrypt.DefaultCost)
		})
		_ = bcrypt.CompareHashAndPassword(s.dummyHash, []byte(password))
		return Admin{}, ErrBadCredentials
	}
	if err != nil {
		return Admin{}, err
	}
	if bcrypt.CompareHashAndPassword([]byte(hash), []byte(password)) != nil {
		return Admin{}, ErrBadCredentials
	}
	return admin, nil
}

func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func randomToken() (string, error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw[:]), nil
}

// Login checks credentials and returns a new session token.
func (s *Store) Login(username, password string) (string, error) {
	admin, err := s.verify(username, password)
	if err != nil {
		return "", err
	}
	token, err := randomToken()
	if err != nil {
		return "", err
	}
	now := time.Now()
	if _, err := s.db.Exec(`DELETE FROM dashboard_sessions WHERE expires_at <= ?`, now.Unix()); err != nil {
		return "", err
	}
	if _, err := s.db.Exec(`INSERT INTO dashboard_sessions (token_hash, admin_id, expires_at) VALUES (?, ?, ?)`,
		hashToken(token), admin.ID, now.Add(sessionLifetime).Unix()); err != nil {
		return "", err
	}
	return token, nil
}

func (s *Store) Session(token string) (Admin, bool) {
	if len(token) != 64 {
		return Admin{}, false
	}
	var admin Admin
	err := s.db.QueryRow(`
		SELECT a.id, a.username, a.created_at
		FROM dashboard_sessions s JOIN dashboard_admins a ON a.id = s.admin_id
		WHERE s.token_hash = ? AND s.expires_at > ?
	`, hashToken(token), time.Now().Unix()).Scan(&admin.ID, &admin.Username, &admin.CreatedAt)
	return admin, err == nil
}

func (s *Store) Logout(token string) error {
	_, err := s.db.Exec(`DELETE FROM dashboard_sessions WHERE token_hash = ?`, hashToken(token))
	return err
}

func (s *Store) Audit(admin, action, remoteIP string) {
	if _, err := s.db.Exec(`INSERT INTO dashboard_audit_log (admin, action, remote_ip) VALUES (?, ?, ?)`, admin, action, remoteIP); err != nil {
		fmt.Fprintf(os.Stderr, "dashboard audit log: %v\n", err)
	}
}

type AuditEntry struct {
	Admin, Action, RemoteIP, CreatedAt string
}

func (s *Store) RecentAudit(limit int) ([]AuditEntry, error) {
	rows, err := s.db.Query(`SELECT admin, action, remote_ip, created_at FROM dashboard_audit_log ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var entries []AuditEntry
	for rows.Next() {
		var entry AuditEntry
		if err := rows.Scan(&entry.Admin, &entry.Action, &entry.RemoteIP, &entry.CreatedAt); err != nil {
			return nil, err
		}
		entries = append(entries, entry)
	}
	return entries, rows.Err()
}
