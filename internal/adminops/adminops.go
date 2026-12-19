// Package adminops holds the site's administrative operations. Both the
// interactive admin.go tool and the local-network dashboard call these, so the
// two always behave the same.
//
// Every function takes the users database (internal/database/users.db) or the
// music database. Callers should open the users database with foreign keys on
// so that removing a user also removes their dependent rows.
package adminops

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"
)

var (
	ErrUserNotFound  = errors.New("user does not exist")
	ErrTrackNotFound = errors.New("track does not exist")
)

// LeaderboardSection is one Jaylive leaderboard column.
type LeaderboardSection struct {
	Key    string
	Name   string
	Column string
}

// LeaderboardSections lists the sections a user can be removed from.
var LeaderboardSections = []LeaderboardSection{
	{Key: "total_kills", Name: "Total kills", Column: "total_kills"},
	{Key: "best_run_kills", Name: "Kills in one run", Column: "best_run_kills"},
	{Key: "best_run_seconds", Name: "Most time in one run", Column: "best_run_seconds"},
	{Key: "level", Name: "Level", Column: "level"},
}

func validateUsername(username string) (string, error) {
	username = strings.TrimSpace(username)
	if username == "" {
		return "", errors.New("username is required")
	}
	if len(username) > 64 || strings.ContainsAny(username, "\r\n\t") {
		return "", errors.New("username must be at most 64 characters on one line")
	}
	return username, nil
}

func userID(q interface {
	QueryRow(query string, args ...any) *sql.Row
}, username string) (int64, error) {
	var id int64
	err := q.QueryRow(`SELECT id FROM users WHERE username = ?`, username).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("%w: %q", ErrUserNotFound, username)
	}
	if err != nil {
		return 0, fmt.Errorf("look up user: %w", err)
	}
	return id, nil
}

// AddUser creates an account with a bcrypt-hashed password.
func AddUser(db *sql.DB, username, password string) error {
	username, err := validateUsername(username)
	if err != nil {
		return err
	}
	if password == "" {
		return errors.New("password is required")
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return fmt.Errorf("hash password: %w", err)
	}
	var duplicate int
	if err := db.QueryRow(`SELECT EXISTS(SELECT 1 FROM users WHERE username = ? COLLATE NOCASE)`, username).Scan(&duplicate); err != nil {
		return fmt.Errorf("check username: %w", err)
	}
	if duplicate != 0 {
		return fmt.Errorf("username %q is already in use", username)
	}
	if _, err := db.Exec(`INSERT INTO users (username, password_hash) VALUES (?, ?)`, username, string(hash)); err != nil {
		return fmt.Errorf("add user: %w", err)
	}
	return nil
}

// UserSummary is one row of the user overview.
type UserSummary struct {
	ID             int64
	Username       string
	CreatedAt      string
	ActiveSessions int
	Gold           int
	GameLevel      int
	TotalKills     int
	ChatMessages   int
	TypingBestWPM  int
}

// ListUsers returns every user with their activity figures.
func ListUsers(db *sql.DB) ([]UserSummary, error) {
	rows, err := db.Query(`
		SELECT u.id, u.username, u.created_at,
			(SELECT COUNT(*) FROM sessions s WHERE s.user_id = u.id AND julianday(s.expires_at) > julianday('now')),
			COALESCE(g.gold, 0), COALESCE(g.game_level, 0), COALESCE(g.lifetime_kills, 0),
			(SELECT COUNT(*) FROM chat_messages m WHERE m.username = u.username),
			COALESCE((SELECT MAX(wpm) FROM typing_scores t WHERE t.user_id = u.id), 0)
		FROM users u
		LEFT JOIN game_profiles g ON g.user_id = u.id
		ORDER BY u.username COLLATE NOCASE
	`)
	if err != nil {
		return nil, fmt.Errorf("list users: %w", err)
	}
	defer rows.Close()
	var users []UserSummary
	for rows.Next() {
		var user UserSummary
		var createdAt sql.NullString
		if err := rows.Scan(&user.ID, &user.Username, &createdAt, &user.ActiveSessions, &user.Gold,
			&user.GameLevel, &user.TotalKills, &user.ChatMessages, &user.TypingBestWPM); err != nil {
			return nil, err
		}
		user.CreatedAt = createdAt.String
		users = append(users, user)
	}
	return users, rows.Err()
}

// RemoveUser deletes an account; with foreign keys on, its sessions, game,
// chat settings and typing rows go with it.
func RemoveUser(db *sql.DB, username string) error {
	username = strings.TrimSpace(username)
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	id, err := userID(tx, username)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM sessions WHERE user_id = ?`, id); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM users WHERE id = ?`, id); err != nil {
		return err
	}
	return tx.Commit()
}

// UnlockLogin clears a user's failed sign-in attempts and lockout. The
// site keys lockouts by lowercase username.
func UnlockLogin(db *sql.DB, username string) (bool, error) {
	username = strings.TrimSpace(username)
	if username == "" {
		return false, errors.New("username is required")
	}
	result, err := db.Exec(`DELETE FROM login_attempts WHERE username = ?`, strings.ToLower(username))
	if err != nil {
		return false, fmt.Errorf("clear sign-in lockout: %w", err)
	}
	cleared, err := result.RowsAffected()
	return cleared > 0, err
}

// LockedOutUsers lists the lowercase usernames currently locked out of sign-in.
func LockedOutUsers(db *sql.DB) (map[string]bool, error) {
	rows, err := db.Query(`SELECT username, lockout_until FROM login_attempts WHERE lockout_until IS NOT NULL`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	locked := map[string]bool{}
	now := time.Now()
	for rows.Next() {
		var username string
		var until sql.NullTime
		if err := rows.Scan(&username, &until); err != nil {
			return nil, err
		}
		if until.Valid && until.Time.After(now) {
			locked[username] = true
		}
	}
	return locked, rows.Err()
}

// ResetPassword sets a new password and signs the user out everywhere.
func ResetPassword(db *sql.DB, username, password string) error {
	if username == "" {
		return fmt.Errorf("username is required")
	}
	if password == "" {
		return fmt.Errorf("password is required")
	}
	passwordHash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return fmt.Errorf("hash new password: %w", err)
	}

	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("begin password reset: %w", err)
	}
	defer tx.Rollback()

	result, err := tx.Exec(`UPDATE users SET password_hash = ? WHERE username = ?`, string(passwordHash), username)
	if err != nil {
		return fmt.Errorf("update password: %w", err)
	}
	updated, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("check password update: %w", err)
	}
	if updated == 0 {
		return fmt.Errorf("user %q does not exist", username)
	}
	if _, err := tx.Exec(`DELETE FROM sessions WHERE user_id = (SELECT id FROM users WHERE username = ?)`, username); err != nil {
		return fmt.Errorf("revoke user sessions: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("save password reset: %w", err)
	}
	return nil
}

// RevokeSessions signs a user out on every device.
func RevokeSessions(db *sql.DB, username string) (int64, error) {
	id, err := userID(db, strings.TrimSpace(username))
	if err != nil {
		return 0, err
	}
	result, err := db.Exec(`DELETE FROM sessions WHERE user_id = ?`, id)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

// DeleteChatHistory removes every global chat message.
func DeleteChatHistory(db *sql.DB) (int64, error) {
	result, err := db.Exec(`DELETE FROM chat_messages`)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

// ResetLeaderboards clears every Jaylive leaderboard and level.
func ResetLeaderboards(db *sql.DB) (int64, error) {
	tx, err := db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	result, err := tx.Exec(`DELETE FROM game_leaderboard`)
	if err != nil {
		return 0, err
	}
	deleted, err := result.RowsAffected()
	if err != nil {
		return 0, err
	}
	if _, err := tx.Exec(`UPDATE game_profiles SET lifetime_kills = 0, game_level = 0, game_xp = 0`); err != nil {
		return 0, err
	}
	return deleted, tx.Commit()
}

// GiveGold adds Jaylive gold and returns the new balance.
func GiveGold(db *sql.DB, username string, amount int) (int, error) {
	if strings.TrimSpace(username) == "" {
		return 0, fmt.Errorf("username is required")
	}
	if amount <= 0 {
		return 0, fmt.Errorf("gold amount must be a positive whole number")
	}
	tx, err := db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	id, err := userID(tx, username)
	if err != nil {
		return 0, err
	}
	if _, err := tx.Exec(`
		INSERT INTO game_profiles (user_id, username, gold)
		VALUES (?, ?, 0)
		ON CONFLICT(user_id) DO NOTHING
	`, id, username); err != nil {
		return 0, err
	}
	if _, err := tx.Exec(`
		UPDATE game_profiles
		SET gold = gold + ?, username = ?, updated_at = CURRENT_TIMESTAMP
		WHERE user_id = ?
	`, amount, username, id); err != nil {
		return 0, err
	}
	var balance int
	if err := tx.QueryRow(`SELECT gold FROM game_profiles WHERE user_id = ?`, id).Scan(&balance); err != nil {
		return 0, err
	}
	return balance, tx.Commit()
}

// DeductGold removes Jaylive gold (never below zero) and returns the balance.
func DeductGold(db *sql.DB, username string, amount int) (int, error) {
	if strings.TrimSpace(username) == "" {
		return 0, fmt.Errorf("username is required")
	}
	if amount <= 0 {
		return 0, fmt.Errorf("gold amount must be a positive whole number")
	}

	tx, err := db.Begin()
	if err != nil {
		return 0, fmt.Errorf("begin gold removal: %w", err)
	}
	defer tx.Rollback()

	var id int64
	if err := tx.QueryRow(`SELECT id FROM users WHERE username = ?`, username).Scan(&id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, fmt.Errorf("user %q does not exist", username)
		}
		return 0, fmt.Errorf("look up user: %w", err)
	}

	result, err := tx.Exec(`
		UPDATE game_profiles
		SET gold = gold - ?, updated_at = CURRENT_TIMESTAMP
		WHERE user_id = ? AND gold >= ?
	`, amount, id, amount)
	if err != nil {
		return 0, fmt.Errorf("remove Jaylive gold: %w", err)
	}
	updated, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("verify Jaylive gold removal: %w", err)
	}
	if updated == 0 {
		var exists int
		if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM game_profiles WHERE user_id = ?)`, id).Scan(&exists); err != nil {
			return 0, fmt.Errorf("check Jaylive profile: %w", err)
		}
		if exists == 0 {
			return 0, fmt.Errorf("user %q does not have a Jaylive profile", username)
		}
		return 0, fmt.Errorf("user %q does not have enough gold", username)
	}

	var balance int
	if err := tx.QueryRow(`SELECT gold FROM game_profiles WHERE user_id = ?`, id).Scan(&balance); err != nil {
		return 0, fmt.Errorf("read remaining Jaylive gold: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("save Jaylive gold removal: %w", err)
	}
	return balance, nil
}

// RemoveFromLeaderboardSection zeroes one leaderboard column for a user.
func RemoveFromLeaderboardSection(db *sql.DB, username, sectionKey string) (LeaderboardSection, error) {
	var section LeaderboardSection
	for _, candidate := range LeaderboardSections {
		if candidate.Key == sectionKey {
			section = candidate
		}
	}
	if section.Key == "" {
		return section, errors.New("unknown leaderboard section")
	}
	if strings.TrimSpace(username) == "" {
		return section, errors.New("username is required")
	}

	tx, err := db.Begin()
	if err != nil {
		return section, err
	}
	defer tx.Rollback()
	id, err := userID(tx, username)
	if err != nil {
		return section, err
	}
	result, err := tx.Exec(`
		UPDATE game_leaderboard
		SET `+section.Column+` = 0, username = ?, updated_at = CURRENT_TIMESTAMP
		WHERE user_id = ?
	`, username, id)
	if err != nil {
		return section, err
	}
	updated, err := result.RowsAffected()
	if err != nil {
		return section, err
	}
	if updated == 0 {
		return section, fmt.Errorf("user %q does not have a leaderboard row", username)
	}
	switch section.Column {
	case "total_kills":
		_, err = tx.Exec(`UPDATE game_profiles SET lifetime_kills = 0, username = ?, updated_at = CURRENT_TIMESTAMP WHERE user_id = ?`, username, id)
	case "level":
		_, err = tx.Exec(`UPDATE game_profiles SET game_level = 0, game_xp = 0, username = ?, updated_at = CURRENT_TIMESTAMP WHERE user_id = ?`, username, id)
	}
	if err != nil {
		return section, err
	}
	return section, tx.Commit()
}

// Track is one music library entry.
type Track struct {
	ID         string
	Title      string
	Artist     string
	Album      string
	Duration   int
	UploadedBy string
	CreatedAt  string
}

// ListTracks returns the music library, newest first.
func ListTracks(musicDB *sql.DB) ([]Track, error) {
	rows, err := musicDB.Query(`
		SELECT s.id, s.title, s.artist, s.album, s.duration_seconds,
			COALESCE(u.username, CAST(s.uploaded_by AS TEXT)), s.created_at
		FROM songs s
		LEFT JOIN users u ON u.id = s.uploaded_by
		ORDER BY s.created_at DESC, s.id
	`)
	if err != nil {
		return nil, fmt.Errorf("list music tracks: %w", err)
	}
	defer rows.Close()
	var tracks []Track
	for rows.Next() {
		var track Track
		var createdAt sql.NullString
		if err := rows.Scan(&track.ID, &track.Title, &track.Artist, &track.Album, &track.Duration, &track.UploadedBy, &createdAt); err != nil {
			return nil, err
		}
		track.CreatedAt = createdAt.String
		tracks = append(tracks, track)
	}
	return tracks, rows.Err()
}

// RenameTrack changes a music track's title.
func RenameTrack(musicDB *sql.DB, songID, title string) error {
	songID = strings.TrimSpace(songID)
	title = strings.TrimSpace(title)
	if songID == "" {
		return fmt.Errorf("track ID is required")
	}
	if title == "" {
		return fmt.Errorf("track title is required")
	}

	result, err := musicDB.Exec(`UPDATE songs SET title = ? WHERE id = ?`, title, songID)
	if err != nil {
		return fmt.Errorf("rename music track: %w", err)
	}
	updated, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("verify music track rename: %w", err)
	}
	if updated == 0 {
		return fmt.Errorf("track %q does not exist", songID)
	}
	return nil
}

// RemoveTrack deletes a track record (and its favorites and playlist entries)
// and its MP3 file. The file is moved aside first so that a failed database
// change can put it back.
func RemoveTrack(musicDB *sql.DB, uploadDir, songID string) error {
	songID = strings.TrimSpace(songID)
	if songID == "" {
		return fmt.Errorf("track ID is required")
	}

	tx, err := musicDB.Begin()
	if err != nil {
		return fmt.Errorf("begin music track removal: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	var fileName string
	if err := tx.QueryRow(`SELECT file_path FROM songs WHERE id = ?`, songID).Scan(&fileName); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("track %q does not exist", songID)
		}
		return fmt.Errorf("look up music track: %w", err)
	}
	if fileName == "" || filepath.Base(fileName) != fileName || strings.ToLower(filepath.Ext(fileName)) != ".mp3" {
		return fmt.Errorf("track %q has an invalid stored file path", songID)
	}

	filePath := filepath.Join(uploadDir, fileName)
	var stagedPath string
	if _, err := os.Stat(filePath); err == nil {
		temporary, err := os.CreateTemp(uploadDir, ".admin-delete-*.tmp")
		if err != nil {
			return fmt.Errorf("prepare track file removal: %w", err)
		}
		stagedPath = temporary.Name()
		if err := temporary.Close(); err != nil {
			_ = os.Remove(stagedPath)
			return fmt.Errorf("prepare track file removal: %w", err)
		}
		if err := os.Remove(stagedPath); err != nil {
			return fmt.Errorf("prepare track file removal: %w", err)
		}
		if err := os.Rename(filePath, stagedPath); err != nil {
			return fmt.Errorf("stage track file for removal: %w", err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect track file: %w", err)
	}

	restoreStagedFile := func() error {
		if stagedPath == "" {
			return nil
		}
		if err := os.Rename(stagedPath, filePath); err != nil {
			return fmt.Errorf("restore track file after failed removal: %w", err)
		}
		return nil
	}
	rollback := func(cause error) error {
		rollbackErr := tx.Rollback()
		restoreErr := restoreStagedFile()
		return errors.Join(cause, rollbackErr, restoreErr)
	}

	result, err := tx.Exec(`DELETE FROM songs WHERE id = ?`, songID)
	if err != nil {
		return rollback(fmt.Errorf("remove music track record: %w", err))
	}
	deleted, err := result.RowsAffected()
	if err != nil {
		return rollback(fmt.Errorf("verify music track removal: %w", err))
	}
	if deleted != 1 {
		return rollback(fmt.Errorf("track %q does not exist", songID))
	}
	if err := tx.Commit(); err != nil {
		restoreErr := restoreStagedFile()
		return errors.Join(fmt.Errorf("commit music track removal: %w", err), restoreErr)
	}
	committed = true

	if stagedPath != "" {
		if err := os.Remove(stagedPath); err != nil {
			return fmt.Errorf("track %q was removed from the library, but its MP3 file could not be deleted: %w", songID, err)
		}
	}
	return nil
}
