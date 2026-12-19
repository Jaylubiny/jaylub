//go:build ignore

// Command clear_music_library backs up the music database, clears all song
// rows and moves the MP3 files into a quarantine folder so they can be
// recovered.
//
//	go run tools/clear_music_library.go            # preview only
//	go run tools/clear_music_library.go --apply    # perform the cleanup
//
// Stop the Jaylub service before running it with --apply.
package main

import (
	"bufio"
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	_ "github.com/mattn/go-sqlite3"
)

const confirmation = "DELETE ALL MUSIC"

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("clear_music_library", flag.ContinueOnError)
	flags.SetOutput(stderr)
	dbFlag := flags.String("db", "internal/database/music.db", "music database path, relative to the project root")
	mediaFlag := flags.String("media-dir", "data/mp3s", "MP3 directory, relative to the project root")
	apply := flags.Bool("apply", false, "perform the cleanup after an exact interactive confirmation; otherwise preview only")
	if err := flags.Parse(args); err != nil {
		return 2
	}

	fail := func(err error) int {
		fmt.Fprintf(stderr, "Music cleanup failed: %v\n", err)
		return 1
	}

	root, err := projectRoot()
	if err != nil {
		return fail(err)
	}
	databasePath, err := resolveProjectPath(root, *dbFlag)
	if err != nil {
		return fail(err)
	}
	mediaDir, err := resolveProjectPath(root, *mediaFlag)
	if err != nil {
		return fail(err)
	}
	if err := requireRegularFile(databasePath); err != nil {
		return fail(fmt.Errorf("music database is missing or is a symlink: %s", databasePath))
	}
	if err := requireDirectory(mediaDir); err != nil {
		return fail(fmt.Errorf("MP3 directory is missing or is a symlink: %s", mediaDir))
	}

	readOnly, err := openDatabase(databasePath, true)
	if err != nil {
		return fail(err)
	}
	tracks, err := func() (int, error) {
		defer readOnly.Close()
		if err := verifyDatabase(context.Background(), readOnly); err != nil {
			return 0, err
		}
		return songCount(context.Background(), readOnly)
	}()
	if err != nil {
		return fail(err)
	}
	files, err := listMP3Files(mediaDir)
	if err != nil {
		return fail(err)
	}

	fmt.Fprintf(stdout, "Project:       %s\n", root)
	fmt.Fprintf(stdout, "Database:      %s\n", databasePath)
	fmt.Fprintf(stdout, "MP3 directory: %s\n", mediaDir)
	fmt.Fprintf(stdout, "Song rows:     %d\n", tracks)
	fmt.Fprintf(stdout, "MP3 files:     %d (direct children only)\n", len(files))
	if !*apply {
		fmt.Fprintln(stdout, "Preview only; nothing was changed. Re-run with --apply to continue.")
		return 0
	}

	fmt.Fprintln(stdout, "Stop the Jaylub service before continuing.")
	fmt.Fprintln(stdout, "The database will be backed up and MP3 files moved to a quarantine folder.")
	fmt.Fprintf(stdout, "Type %q to proceed: ", confirmation)
	typed, err := bufio.NewReader(stdin).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return fail(err)
	}
	if strings.TrimRight(typed, "\r\n") != confirmation {
		fmt.Fprintln(stdout, "Confirmation did not match; nothing was changed.")
		return 1
	}

	archiveDir, removedTracks, quarantinedFiles, err := clearLibrary(databasePath, mediaDir, stderr)
	if err != nil {
		return fail(err)
	}
	fmt.Fprintln(stdout, "Music library cleared.")
	fmt.Fprintf(stdout, "Song rows removed: %d\n", removedTracks)
	fmt.Fprintf(stdout, "MP3 files quarantined: %d\n", quarantinedFiles)
	fmt.Fprintf(stdout, "Database backup and recoverable MP3 files: %s\n", archiveDir)
	fmt.Fprintln(stdout, "Keep this archive until you have verified the result.")
	return 0
}

// projectRoot is the repository root: the parent of this tool's directory
// when run with "go run", otherwise the working directory.
func projectRoot() (string, error) {
	if _, file, _, ok := runtime.Caller(0); ok && filepath.IsAbs(file) {
		candidate := filepath.Dir(filepath.Dir(file))
		if _, err := os.Stat(filepath.Join(candidate, "go.mod")); err == nil {
			return candidate, nil
		}
	}
	return os.Getwd()
}

func resolveProjectPath(root, rawPath string) (string, error) {
	path := rawPath
	if !filepath.IsAbs(path) {
		path = filepath.Join(root, path)
	}
	candidate, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	if !within(root, candidate) {
		return "", fmt.Errorf("path must remain inside the project directory: %s", rawPath)
	}
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", err
	}
	if resolved, err := filepath.EvalSymlinks(candidate); err == nil && !within(resolvedRoot, resolved) {
		return "", fmt.Errorf("path resolves outside the project directory: %s", rawPath)
	}
	return candidate, nil
}

func within(root, path string) bool {
	relative, err := filepath.Rel(root, path)
	return err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))
}

func requireRegularFile(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New("not a regular file")
	}
	return nil
}

func requireDirectory(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return errors.New("not a directory")
	}
	return nil
}

func openDatabase(path string, readOnly bool) (*sql.DB, error) {
	query := "_foreign_keys=on&_busy_timeout=30000"
	if readOnly {
		query += "&mode=ro"
	}
	db, err := sql.Open("sqlite3", "file:"+path+"?"+query)
	if err != nil {
		return nil, err
	}
	if err := db.Ping(); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

type querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// listMP3Files returns the .mp3 files directly inside mediaDir and refuses to
// continue if any of them is a symlink.
func listMP3Files(mediaDir string) ([]string, error) {
	if err := requireDirectory(mediaDir); err != nil {
		return nil, fmt.Errorf("MP3 directory is missing or is a symlink: %s", mediaDir)
	}
	entries, err := os.ReadDir(mediaDir)
	if err != nil {
		return nil, err
	}
	var files []string
	for _, entry := range entries {
		if strings.ToLower(filepath.Ext(entry.Name())) != ".mp3" {
			continue
		}
		path := filepath.Join(mediaDir, entry.Name())
		if entry.Type()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("refusing to move symlink instead of an MP3 file: %s", path)
		}
		if entry.Type().IsRegular() {
			files = append(files, path)
		}
	}
	sort.Strings(files)
	return files, nil
}

func songCount(ctx context.Context, db querier) (int, error) {
	var exists int
	if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = 'songs')`).Scan(&exists); err != nil {
		return 0, err
	}
	if exists == 0 {
		return 0, errors.New("music database does not contain the expected songs table")
	}
	rows, err := db.QueryContext(ctx, `PRAGMA table_info(songs)`)
	if err != nil {
		return 0, err
	}
	hasFilePath := false
	for rows.Next() {
		var cid, notNull, primaryKey int
		var name, columnType string
		var defaultValue sql.NullString
		if err := rows.Scan(&cid, &name, &columnType, &notNull, &defaultValue, &primaryKey); err != nil {
			rows.Close()
			return 0, err
		}
		if name == "file_path" {
			hasFilePath = true
		}
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}
	if !hasFilePath {
		return 0, errors.New("songs table is missing the expected file_path column")
	}
	var count int
	err = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM songs`).Scan(&count)
	return count, err
}

func verifyDatabase(ctx context.Context, db querier) error {
	var result string
	if err := db.QueryRowContext(ctx, `PRAGMA integrity_check`).Scan(&result); err != nil {
		return err
	}
	if result != "ok" {
		return fmt.Errorf("music database integrity check failed: %s", result)
	}
	_, err := songCount(ctx, db)
	return err
}

func makeBackup(databasePath, backupPath string) error {
	db, err := openDatabase(databasePath, false)
	if err != nil {
		return err
	}
	defer db.Close()
	// VACUUM INTO writes a consistent snapshot even while others read.
	if _, err := db.Exec(`VACUUM INTO ?`, backupPath); err != nil {
		return err
	}
	return os.Chmod(backupPath, 0600)
}

type movedFile struct {
	original, quarantined string
}

func restoreQuarantinedFiles(moved []movedFile) []string {
	var failures []string
	for i := len(moved) - 1; i >= 0; i-- {
		file := moved[i]
		if _, err := os.Lstat(file.original); err == nil {
			failures = append(failures, fmt.Sprintf("%s -> %s: refusing to overwrite %s", file.quarantined, file.original, file.original))
			continue
		}
		if err := os.Rename(file.quarantined, file.original); err != nil {
			failures = append(failures, fmt.Sprintf("%s -> %s: %v", file.quarantined, file.original, err))
		}
	}
	return failures
}

// clearLibrary backs up the database, then in one immediate transaction moves
// every MP3 into quarantine and deletes all song rows (cascading to favorites
// and playlist entries). On any failure the files are moved back.
func clearLibrary(databasePath, mediaDir string, stderr io.Writer) (archiveDir string, removedSongs, quarantined int, err error) {
	if requireRegularFile(databasePath) != nil {
		return "", 0, 0, fmt.Errorf("music database is missing or is a symlink: %s", databasePath)
	}
	if requireDirectory(mediaDir) != nil {
		return "", 0, 0, fmt.Errorf("MP3 directory is missing or is a symlink: %s", mediaDir)
	}
	if databasePath, err = filepath.EvalSymlinks(databasePath); err != nil {
		return "", 0, 0, err
	}
	if mediaDir, err = filepath.EvalSymlinks(mediaDir); err != nil {
		return "", 0, 0, err
	}

	check, err := openDatabase(databasePath, true)
	if err != nil {
		return "", 0, 0, err
	}
	err = verifyDatabase(context.Background(), check)
	check.Close()
	if err != nil {
		return "", 0, 0, err
	}

	timestamp := time.Now().UTC().Format("20060102T150405.000000Z")
	timestamp = strings.Replace(timestamp, ".", "", 1)
	archiveDir = filepath.Join(filepath.Dir(mediaDir), "music-cleanup-"+timestamp)
	if err := os.Mkdir(archiveDir, 0700); err != nil {
		return "", 0, 0, err
	}
	quarantineDir := filepath.Join(archiveDir, "mp3s")
	if err := os.Mkdir(quarantineDir, 0700); err != nil {
		os.Remove(archiveDir)
		return "", 0, 0, err
	}
	backupPath := filepath.Join(archiveDir, "music.db")
	if err := makeBackup(databasePath, backupPath); err != nil {
		os.Remove(backupPath)
		os.Remove(quarantineDir)
		os.Remove(archiveDir)
		return "", 0, 0, err
	}

	db, err := openDatabase(databasePath, false)
	if err != nil {
		return "", 0, 0, err
	}
	defer db.Close()
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		return "", 0, 0, err
	}
	defer conn.Close()

	var moved []movedFile
	committed := false
	defer func() {
		if committed {
			return
		}
		_, _ = conn.ExecContext(ctx, `ROLLBACK`)
		if failures := restoreQuarantinedFiles(moved); len(failures) > 0 {
			fmt.Fprintf(stderr, "Could not restore all MP3 files; their recoverable copies remain in %s:\n", quarantineDir)
			for _, failure := range failures {
				fmt.Fprintf(stderr, "  %s\n", failure)
			}
		}
	}()

	if _, err := conn.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		return "", 0, 0, err
	}
	if err := verifyDatabase(ctx, conn); err != nil {
		return "", 0, 0, err
	}
	files, err := listMP3Files(mediaDir)
	if err != nil {
		return "", 0, 0, err
	}
	currentSongs, err := songCount(ctx, conn)
	if err != nil {
		return "", 0, 0, err
	}

	for _, source := range files {
		destination := filepath.Join(quarantineDir, filepath.Base(source))
		if err := os.Rename(source, destination); err != nil {
			return "", 0, 0, err
		}
		moved = append(moved, movedFile{original: source, quarantined: destination})
	}

	result, err := conn.ExecContext(ctx, `DELETE FROM songs`)
	if err != nil {
		return "", 0, 0, err
	}
	deleted, err := result.RowsAffected()
	if err != nil {
		return "", 0, 0, err
	}
	if int(deleted) != currentSongs {
		return "", 0, 0, fmt.Errorf("song count changed during cleanup (expected %d, deleted %d)", currentSongs, deleted)
	}
	remaining, err := songCount(ctx, conn)
	if err != nil {
		return "", 0, 0, err
	}
	if remaining != 0 {
		return "", 0, 0, fmt.Errorf("database still contains %d song rows", remaining)
	}
	rows, err := conn.QueryContext(ctx, `PRAGMA foreign_key_check`)
	if err != nil {
		return "", 0, 0, err
	}
	violations := rows.Next()
	if err := rows.Close(); err != nil {
		return "", 0, 0, err
	}
	if violations {
		return "", 0, 0, errors.New("database has foreign-key violations")
	}
	if _, err := conn.ExecContext(ctx, `COMMIT`); err != nil {
		return "", 0, 0, err
	}
	committed = true
	return archiveDir, currentSongs, len(files), nil
}
