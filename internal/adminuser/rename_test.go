package adminuser

import (
	"database/sql"
	"path/filepath"
	"testing"

	_ "github.com/mattn/go-sqlite3"
)

func TestRenameUpdatesUserAndDependentRecords(t *testing.T) {
	usersDBPath := filepath.Join(t.TempDir(), "users.db")
	emailDBPath := filepath.Join(t.TempDir(), "emails.db")
	db := openDB(t, usersDBPath, `
		CREATE TABLE users (id INTEGER PRIMARY KEY, username TEXT NOT NULL UNIQUE);
		CREATE TABLE game_profiles (user_id INTEGER PRIMARY KEY, username TEXT NOT NULL);
		CREATE TABLE game_leaderboard (user_id INTEGER PRIMARY KEY, username TEXT NOT NULL);
		CREATE TABLE self_chat_messages (user_id INTEGER NOT NULL, username TEXT NOT NULL);
		CREATE TABLE chat_messages (username TEXT NOT NULL);
		CREATE TABLE chat_coin_gifts (
			sender_user_id INTEGER NOT NULL,
			sender_username TEXT NOT NULL,
			recipient_user_id INTEGER,
			recipient_username TEXT,
			claimed_by_user_id INTEGER,
			claimed_by_username TEXT
		);
		CREATE TABLE login_attempts (username TEXT PRIMARY KEY);
		INSERT INTO users VALUES (1, 'old-name');
		INSERT INTO game_profiles VALUES (1, 'old-name');
		INSERT INTO game_leaderboard VALUES (1, 'old-name');
		INSERT INTO self_chat_messages VALUES (1, 'old-name');
		INSERT INTO chat_messages VALUES ('old-name');
		INSERT INTO chat_coin_gifts VALUES (1, 'old-name', 2, 'other', 1, 'old-name');
		INSERT INTO login_attempts VALUES ('old-name');
		INSERT INTO login_attempts VALUES ('new-name');
	`)
	defer db.Close()

	emailDB := openDB(t, emailDBPath, `
		CREATE TABLE emails (sender TEXT NOT NULL, recipient TEXT NOT NULL);
		INSERT INTO emails VALUES ('old-name@jaylub.com', 'other@jaylub.com');
		INSERT INTO emails VALUES ('outside@example.com', 'old-name@jaylub.com');
	`)
	if err := emailDB.Close(); err != nil {
		t.Fatal(err)
	}

	if err := Rename(db, emailDBPath, " old-name ", " new-name "); err != nil {
		t.Fatalf("Rename() error = %v", err)
	}

	checks := []struct {
		query string
		want  string
	}{
		{`SELECT username FROM users WHERE id = 1`, "new-name"},
		{`SELECT username FROM game_profiles WHERE user_id = 1`, "new-name"},
		{`SELECT username FROM game_leaderboard WHERE user_id = 1`, "new-name"},
		{`SELECT username FROM self_chat_messages WHERE user_id = 1`, "new-name"},
		{`SELECT username FROM chat_messages`, "old-name"},
		{`SELECT sender_username || ':' || recipient_username || ':' || claimed_by_username FROM chat_coin_gifts`, "new-name:other:new-name"},
	}
	for _, check := range checks {
		var got string
		if err := db.QueryRow(check.query).Scan(&got); err != nil {
			t.Fatalf("query %q: %v", check.query, err)
		}
		if got != check.want {
			t.Errorf("%q = %q, want %q", check.query, got, check.want)
		}
	}

	var lockouts int
	if err := db.QueryRow(`SELECT COUNT(*) FROM login_attempts`).Scan(&lockouts); err != nil {
		t.Fatal(err)
	}
	if lockouts != 0 {
		t.Errorf("login attempts remaining = %d, want 0", lockouts)
	}

	renamedEmailDB, err := sql.Open("sqlite3", emailDBPath)
	if err != nil {
		t.Fatal(err)
	}
	defer renamedEmailDB.Close()
	var sender, recipient string
	if err := renamedEmailDB.QueryRow(`SELECT sender, recipient FROM emails ORDER BY rowid LIMIT 1`).Scan(&sender, &recipient); err != nil {
		t.Fatal(err)
	}
	if sender != "new-name@jaylub.com" || recipient != "other@jaylub.com" {
		t.Errorf("renamed sent email = (%q, %q)", sender, recipient)
	}
	if err := renamedEmailDB.QueryRow(`SELECT sender, recipient FROM emails ORDER BY rowid DESC LIMIT 1`).Scan(&sender, &recipient); err != nil {
		t.Fatal(err)
	}
	if sender != "outside@example.com" || recipient != "new-name@jaylub.com" {
		t.Errorf("renamed received email = (%q, %q)", sender, recipient)
	}
}

func TestRenameRejectsMissingAndDuplicateUsers(t *testing.T) {
	db := openDB(t, filepath.Join(t.TempDir(), "users.db"), `
		CREATE TABLE users (id INTEGER PRIMARY KEY, username TEXT NOT NULL UNIQUE);
		INSERT INTO users VALUES (1, 'alice');
		INSERT INTO users VALUES (2, 'bob');
	`)
	defer db.Close()

	for _, test := range []struct {
		oldUsername string
		newUsername string
	}{
		{"missing", "new"},
		{"alice", "BOB"},
		{"alice", ""},
		{"alice", "alice"},
	} {
		if err := Rename(db, filepath.Join(t.TempDir(), "absent.db"), test.oldUsername, test.newUsername); err == nil {
			t.Errorf("Rename(%q, %q) succeeded; want error", test.oldUsername, test.newUsername)
		}
	}

	var username string
	if err := db.QueryRow(`SELECT username FROM users WHERE id = 1`).Scan(&username); err != nil {
		t.Fatal(err)
	}
	if username != "alice" {
		t.Fatalf("failed rename changed username to %q", username)
	}
}

func TestRenameWorksWithMinimalAdminSchema(t *testing.T) {
	db := openDB(t, filepath.Join(t.TempDir(), "users.db"), `
		CREATE TABLE users (id INTEGER PRIMARY KEY, username TEXT NOT NULL UNIQUE);
		INSERT INTO users VALUES (1, 'alice');
	`)
	defer db.Close()

	if err := Rename(db, filepath.Join(t.TempDir(), "absent.db"), "alice", "new-alice"); err != nil {
		t.Fatalf("Rename() with minimal schema error = %v", err)
	}

	var username string
	if err := db.QueryRow(`SELECT username FROM users WHERE id = 1`).Scan(&username); err != nil {
		t.Fatal(err)
	}
	if username != "new-alice" {
		t.Fatalf("username = %q, want new-alice", username)
	}
}

func openDB(t *testing.T, path, schema string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	return db
}
