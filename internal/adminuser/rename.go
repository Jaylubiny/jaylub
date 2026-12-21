package adminuser

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
)

const mailboxDomain = "jaylub.com"

func Rename(db *sql.DB, emailDBPath, oldUsername, newUsername string) error {
	oldUsername = strings.TrimSpace(oldUsername)
	newUsername = strings.TrimSpace(newUsername)
	if oldUsername == "" {
		return errors.New("username to rename is required")
	}
	if newUsername == "" {
		return errors.New("new username is required")
	}
	if oldUsername == newUsername {
		return errors.New("new username must be different")
	}

	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("connect to user database: %w", err)
	}
	defer conn.Close()

	emailDBAttached := false
	if _, err := os.Stat(emailDBPath); err == nil {
		if _, err := conn.ExecContext(ctx, `ATTACH DATABASE ? AS emaildb`, emailDBPath); err != nil {
			return fmt.Errorf("attach email database: %w", err)
		}
		emailDBAttached = true
		defer func() {
			if _, err := conn.ExecContext(ctx, `DETACH DATABASE emaildb`); err != nil {
				fmt.Fprintf(os.Stderr, "detach email database: %v\n", err)
			}
		}()
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("check email database: %w", err)
	}

	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin user rename: %w", err)
	}
	defer tx.Rollback()

	var userID int64
	if err := tx.QueryRow(`SELECT id FROM users WHERE username = ?`, oldUsername).Scan(&userID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("user %q does not exist", oldUsername)
		}
		return fmt.Errorf("find user to rename: %w", err)
	}

	var duplicate int
	if err := tx.QueryRow(`
		SELECT EXISTS (
			SELECT 1 FROM users
			WHERE username = ? COLLATE NOCASE AND id != ?
		)
	`, newUsername, userID).Scan(&duplicate); err != nil {
		return fmt.Errorf("check new username: %w", err)
	}
	if duplicate != 0 {
		return fmt.Errorf("username %q is already in use", newUsername)
	}

	updates := []struct {
		table string
		query string
		args  []any
	}{
		{"users", `UPDATE users SET username = ? WHERE id = ?`, []any{newUsername, userID}},
		{"game_profiles", `UPDATE game_profiles SET username = ? WHERE user_id = ?`, []any{newUsername, userID}},
		{"game_leaderboard", `UPDATE game_leaderboard SET username = ? WHERE user_id = ?`, []any{newUsername, userID}},
		{"self_chat_messages", `UPDATE self_chat_messages SET username = ? WHERE user_id = ?`, []any{newUsername, userID}},
		{"chat_coin_gifts", `
			UPDATE chat_coin_gifts
			SET sender_username = CASE WHEN sender_user_id = ? THEN ? ELSE sender_username END,
				recipient_username = CASE WHEN recipient_user_id = ? THEN ? ELSE recipient_username END,
				claimed_by_username = CASE WHEN claimed_by_user_id = ? THEN ? ELSE claimed_by_username END
			WHERE sender_user_id = ? OR recipient_user_id = ? OR claimed_by_user_id = ?
		`, []any{userID, newUsername, userID, newUsername, userID, newUsername, userID, userID, userID}},
		{"game_relic_trades", `
			UPDATE game_relic_trades
			SET seller_username = CASE WHEN seller_user_id = ? THEN ? ELSE seller_username END,
				target_username = CASE WHEN target_user_id = ? THEN ? ELSE target_username END,
				resolved_by_username = CASE WHEN resolved_by_user_id = ? THEN ? ELSE resolved_by_username END
			WHERE seller_user_id = ? OR target_user_id = ? OR resolved_by_user_id = ?
		`, []any{userID, newUsername, userID, newUsername, userID, newUsername, userID, userID, userID}},
		{"login_attempts", `DELETE FROM login_attempts WHERE lower(username) IN (lower(?), lower(?))`, []any{oldUsername, newUsername}},
	}
	for _, update := range updates {
		var exists int
		if err := tx.QueryRow(`
			SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = ?)
		`, update.table).Scan(&exists); err != nil {
			return fmt.Errorf("check %s table: %w", update.table, err)
		}
		if exists == 0 {
			continue
		}
		if _, err := tx.Exec(update.query, update.args...); err != nil {
			return fmt.Errorf("update user records: %w", err)
		}
	}

	if emailDBAttached {
		var emailsTableExists int
		if err := tx.QueryRow(`
			SELECT EXISTS(SELECT 1 FROM emaildb.sqlite_master WHERE type = 'table' AND name = 'emails')
		`).Scan(&emailsTableExists); err != nil {
			return fmt.Errorf("check emails table: %w", err)
		}
		if emailsTableExists == 0 {
			return errors.New("email database does not contain an emails table")
		}
		oldAddress := strings.ToLower(oldUsername) + "@" + mailboxDomain
		newAddress := strings.ToLower(newUsername) + "@" + mailboxDomain
		if _, err := tx.Exec(`
			UPDATE emaildb.emails
			SET sender = CASE WHEN lower(sender) = ? THEN ? ELSE sender END,
				recipient = CASE WHEN lower(recipient) = ? THEN ? ELSE recipient END
			WHERE lower(sender) = ? OR lower(recipient) = ?
		`, oldAddress, newAddress, oldAddress, newAddress, oldAddress, oldAddress); err != nil {
			return fmt.Errorf("update mailbox addresses: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("save user rename: %w", err)
	}
	return nil
}
