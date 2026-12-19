package dashboard

import (
	"database/sql"
	"io/fs"
	"path/filepath"
	"runtime"
	"time"
)

type overview struct {
	Users, NewUsers7d, ActiveSessions, LockedOut int
	ChatMessages, ChatMessages24h                int
	TypingTests, TypingTests24h                  int
	JaylivePlayers                               int
	JayliveGold                                  int64
	Tracks                                       int
	MusicBytes                                   int64
	Mail                                         *mailOverview
	MailError                                    string
	Uptime                                       string
	MemoryBytes                                  uint64
	Goroutines                                   int
	DiskFree, DiskTotal                          uint64
	DiskKnown                                    bool
	DataBytes                                    int64
	StartedAt                                    string
}

type mailOverview struct {
	Inbox, Sent, Trash, Attachments, Received24h int
	AttachmentBytes                              int64
}

func countInto(db *sql.DB, query string, target *int) error {
	return db.QueryRow(query).Scan(target)
}

func dirSize(path string) int64 {
	var total int64
	_ = filepath.WalkDir(path, func(_ string, entry fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if entry.Type().IsRegular() {
			if info, err := entry.Info(); err == nil {
				total += info.Size()
			}
		}
		return nil
	})
	return total
}

func (s *Server) overview() (overview, error) {
	var o overview
	queries := []struct {
		query  string
		target *int
	}{
		{`SELECT COUNT(*) FROM users`, &o.Users},
		{`SELECT COUNT(*) FROM users WHERE julianday(created_at) > julianday('now', '-7 days')`, &o.NewUsers7d},
		{`SELECT COUNT(DISTINCT user_id) FROM sessions WHERE julianday(expires_at) > julianday('now')`, &o.ActiveSessions},
		{`SELECT COUNT(*) FROM chat_messages`, &o.ChatMessages},
		{`SELECT COUNT(*) FROM chat_messages WHERE julianday(timestamp) > julianday('now', '-1 day')`, &o.ChatMessages24h},
		{`SELECT COUNT(*) FROM typing_scores`, &o.TypingTests},
		{`SELECT COUNT(*) FROM typing_scores WHERE julianday(created_at) > julianday('now', '-1 day')`, &o.TypingTests24h},
		{`SELECT COUNT(*) FROM game_profiles`, &o.JaylivePlayers},
	}
	for _, q := range queries {
		if err := countInto(s.cfg.UsersDB, q.query, q.target); err != nil {
			return o, err
		}
	}
	if err := s.cfg.UsersDB.QueryRow(`SELECT COALESCE(SUM(gold), 0) FROM game_profiles`).Scan(&o.JayliveGold); err != nil {
		return o, err
	}
	if s.cfg.MusicDB != nil {
		if err := countInto(s.cfg.MusicDB, `SELECT COUNT(*) FROM songs`, &o.Tracks); err != nil {
			return o, err
		}
	}
	if s.cfg.MusicUploadDir != "" {
		o.MusicBytes = dirSize(s.cfg.MusicUploadDir)
	}
	if s.cfg.Mail != nil {
		stats, err := s.cfg.Mail.Stats()
		if err != nil {
			o.MailError = err.Error()
		} else {
			o.Mail = &mailOverview{
				Inbox: stats.Inbox, Sent: stats.Sent, Trash: stats.Trash,
				Attachments: stats.Attachments, AttachmentBytes: stats.AttachmentBytes,
				Received24h: stats.ReceivedLast24Hours,
			}
		}
	}
	if s.cfg.DataDir != "" {
		o.DataBytes = dirSize(s.cfg.DataDir)
		o.DiskFree, o.DiskTotal, o.DiskKnown = diskFree(s.cfg.DataDir)
	}

	var memory runtime.MemStats
	runtime.ReadMemStats(&memory)
	o.MemoryBytes = memory.Sys
	o.Goroutines = runtime.NumGoroutine()
	o.Uptime = formatDuration(time.Since(s.started))
	o.StartedAt = s.started.Format("2006-01-02 15:04")
	return o, nil
}
