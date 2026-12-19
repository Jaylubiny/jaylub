// Package dashboard is a private admin dashboard for the local network. It
// listens on its own port, is never routed through cloudflared, and has its
// own administrator accounts.
package dashboard

import (
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"embed"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"jaylub/internal/adminops"
	"jaylub/internal/adminuser"
	"jaylub/internal/email"
)

//go:embed ui
var uiFiles embed.FS

const (
	sessionCookie = "jaylub_dashboard"
	flashCookie   = "jaylub_dashboard_flash"
)

type Config struct {
	UsersDB        *sql.DB
	MusicDB        *sql.DB
	MusicUploadDir string
	EmailDBPath    string
	Mail           *email.Service
	// DataDir is measured for disk usage on the overview.
	DataDir string
	// ExtraHosts are additional Host names to accept, e.g. "jaylub.example".
	ExtraHosts []string
}

type Server struct {
	cfg        Config
	store      *Store
	pages      map[string]*template.Template
	started    time.Time
	extraHosts map[string]bool
	logins     throttle

	setupMu   sync.Mutex
	setupCode string
}

// New builds the dashboard. When no admin exists yet it logs a one-time
// setup code; whoever has the server log can create the first account.
func New(cfg Config, store *Store) (*Server, error) {
	if cfg.UsersDB == nil {
		return nil, errors.New("dashboard needs the users database")
	}
	s := &Server{cfg: cfg, store: store, started: time.Now(), extraHosts: map[string]bool{}, pages: map[string]*template.Template{}}
	for _, host := range cfg.ExtraHosts {
		if host = strings.ToLower(strings.TrimSpace(host)); host != "" {
			s.extraHosts[host] = true
		}
	}
	funcs := template.FuncMap{"bytes": formatBytes, "add": func(a, b int) int { return a + b }}
	for _, page := range []string{"login", "setup", "overview", "users", "user", "music", "site", "admins"} {
		tmpl, err := template.New("layout.html").Funcs(funcs).ParseFS(uiFiles, "ui/layout.html", "ui/"+page+".html")
		if err != nil {
			return nil, fmt.Errorf("parse dashboard page %s: %w", page, err)
		}
		s.pages[page] = tmpl
	}
	count, err := store.AdminCount()
	if err != nil {
		return nil, err
	}
	if count == 0 {
		code, err := randomToken()
		if err != nil {
			return nil, err
		}
		s.setupCode = code[:12]
		log.Printf("Dashboard has no admin yet. Open it on the local network and use setup code %s", s.setupCode)
	}
	return s, nil
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	static, _ := fs.Sub(uiFiles, "ui/static")
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServerFS(static)))

	mux.HandleFunc("GET /login", s.loginPage)
	mux.HandleFunc("POST /login", s.login)
	mux.HandleFunc("GET /setup", s.setupPage)
	mux.HandleFunc("POST /setup", s.setup)
	mux.HandleFunc("POST /logout", s.authed(s.logout))

	mux.HandleFunc("GET /{$}", s.authed(s.overviewPage))
	mux.HandleFunc("GET /users", s.authed(s.usersPage))
	mux.HandleFunc("GET /user", s.authed(s.userPage))
	mux.HandleFunc("GET /music", s.authed(s.musicPage))
	mux.HandleFunc("GET /site", s.authed(s.sitePage))
	mux.HandleFunc("GET /admins", s.authed(s.adminsPage))

	for path, action := range map[string]actionFunc{
		"/users/add":         s.addUser,
		"/users/password":    s.resetPassword,
		"/users/rename":      s.renameUser,
		"/users/remove":      s.removeUser,
		"/users/sessions":    s.revokeSessions,
		"/users/unlock":      s.unlockUser,
		"/users/gold":        s.changeGold,
		"/users/leaderboard": s.removeFromLeaderboard,
		"/music/rename":      s.renameTrack,
		"/music/remove":      s.removeTrack,
		"/site/chat":         s.clearChat,
		"/site/leaderboards": s.resetLeaderboards,
		"/admins/add":        s.addAdmin,
		"/admins/remove":     s.removeAdmin,
		"/admins/password":   s.changeOwnPassword,
	} {
		mux.HandleFunc("POST "+path, s.authed(s.action(action)))
	}
	return s.guard(mux)
}

// ---- sessions, CSRF and flash messages ----

type request struct {
	admin Admin
	token string
}

type authedHandler func(http.ResponseWriter, *http.Request, request)

func (s *Server) authed(next authedHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		cookie, err := r.Cookie(sessionCookie)
		if err == nil {
			if admin, ok := s.store.Session(cookie.Value); ok {
				if r.Method == http.MethodPost && (!sameOrigin(r) || !validCSRF(cookie.Value, r.PostFormValue("csrf"))) {
					http.Error(w, "The form expired. Reload the page and try again.", http.StatusForbidden)
					return
				}
				next(w, r, request{admin: admin, token: cookie.Value})
				return
			}
		}
		if r.Method == http.MethodGet {
			http.Redirect(w, r, "/login", http.StatusSeeOther)
			return
		}
		http.Error(w, "Sign in again.", http.StatusUnauthorized)
	}
}

func csrfToken(session string) string {
	sum := sha256.Sum256([]byte("dashboard-csrf:" + session))
	return hex.EncodeToString(sum[:])
}

func validCSRF(session, token string) bool {
	return subtle.ConstantTimeCompare([]byte(csrfToken(session)), []byte(token)) == 1
}

func setCookie(w http.ResponseWriter, r *http.Request, name, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name: name, Value: value, Path: "/", MaxAge: maxAge,
		HttpOnly: true, SameSite: http.SameSiteStrictMode, Secure: r.TLS != nil,
	})
}

type flash struct {
	Message string
	Error   bool
}

func setFlash(w http.ResponseWriter, r *http.Request, message string, isError bool) {
	kind := "ok"
	if isError {
		kind = "err"
	}
	setCookie(w, r, flashCookie, kind+":"+base64.RawURLEncoding.EncodeToString([]byte(message)), 60)
}

func takeFlash(w http.ResponseWriter, r *http.Request) *flash {
	cookie, err := r.Cookie(flashCookie)
	if err != nil {
		return nil
	}
	setCookie(w, r, flashCookie, "", -1)
	kind, encoded, ok := strings.Cut(cookie.Value, ":")
	message, err := base64.RawURLEncoding.DecodeString(encoded)
	if !ok || err != nil || len(message) > 1000 {
		return nil
	}
	return &flash{Message: string(message), Error: kind == "err"}
}

// ---- rendering ----

type pageData struct {
	Title  string
	Active string
	Admin  string
	CSRF   string
	Flash  *flash
	Data   any
}

func (s *Server) render(w http.ResponseWriter, r *http.Request, page, title string, req *request, data any) {
	view := pageData{Title: title, Active: page, Flash: takeFlash(w, r), Data: data}
	if req != nil {
		view.Admin = req.admin.Username
		view.CSRF = csrfToken(req.token)
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := s.pages[page].Execute(w, view); err != nil {
		log.Printf("dashboard render %s: %v", page, err)
	}
}

func (s *Server) serverError(w http.ResponseWriter, err error) {
	log.Printf("dashboard: %v", err)
	http.Error(w, "Something went wrong. Check the server log.", http.StatusInternalServerError)
}

// ---- sign in and setup ----

func (s *Server) needsSetup() bool {
	s.setupMu.Lock()
	defer s.setupMu.Unlock()
	return s.setupCode != ""
}

func (s *Server) loginPage(w http.ResponseWriter, r *http.Request) {
	if s.needsSetup() {
		http.Redirect(w, r, "/setup", http.StatusSeeOther)
		return
	}
	s.render(w, r, "login", "Sign in", nil, nil)
}

func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	addr, _ := clientAddr(r)
	if !sameOrigin(r) {
		http.Error(w, "Cross-site sign-in refused.", http.StatusForbidden)
		return
	}
	if wait := s.logins.retryAfter(addr); wait > 0 {
		setFlash(w, r, fmt.Sprintf("Too many failed attempts. Try again in %s.", formatDuration(wait)), true)
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	token, err := s.store.Login(r.PostFormValue("username"), r.PostFormValue("password"))
	if errors.Is(err, ErrBadCredentials) {
		s.logins.fail(addr)
		setFlash(w, r, "Wrong username or password.", true)
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	if err != nil {
		s.serverError(w, err)
		return
	}
	s.logins.succeed(addr)
	s.store.Audit(strings.TrimSpace(r.PostFormValue("username")), "signed in", addr.String())
	setCookie(w, r, sessionCookie, token, int(sessionLifetime/time.Second))
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request, req request) {
	if err := s.store.Logout(req.token); err != nil {
		s.serverError(w, err)
		return
	}
	setCookie(w, r, sessionCookie, "", -1)
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

func (s *Server) setupPage(w http.ResponseWriter, r *http.Request) {
	if !s.needsSetup() {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	s.render(w, r, "setup", "Set up the dashboard", nil, nil)
}

func (s *Server) setup(w http.ResponseWriter, r *http.Request) {
	addr, _ := clientAddr(r)
	if !sameOrigin(r) {
		http.Error(w, "Cross-site setup refused.", http.StatusForbidden)
		return
	}
	if wait := s.logins.retryAfter(addr); wait > 0 {
		setFlash(w, r, fmt.Sprintf("Too many failed attempts. Try again in %s.", formatDuration(wait)), true)
		http.Redirect(w, r, "/setup", http.StatusSeeOther)
		return
	}
	s.setupMu.Lock()
	defer s.setupMu.Unlock()
	if s.setupCode == "" {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	if subtle.ConstantTimeCompare([]byte(strings.TrimSpace(r.PostFormValue("code"))), []byte(s.setupCode)) != 1 {
		s.logins.fail(addr)
		setFlash(w, r, "That setup code is wrong. It is printed in the server log.", true)
		http.Redirect(w, r, "/setup", http.StatusSeeOther)
		return
	}
	username, password := r.PostFormValue("username"), r.PostFormValue("password")
	if password != r.PostFormValue("confirm") {
		setFlash(w, r, "The two passwords don't match.", true)
		http.Redirect(w, r, "/setup", http.StatusSeeOther)
		return
	}
	if err := s.store.CreateFirstAdmin(username, password); err != nil {
		setFlash(w, r, err.Error(), true)
		http.Redirect(w, r, "/setup", http.StatusSeeOther)
		return
	}
	s.setupCode = ""
	s.logins.succeed(addr)
	s.store.Audit(strings.TrimSpace(username), "created the first dashboard admin", addr.String())
	setFlash(w, r, "Dashboard admin created. Sign in to continue.", false)
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

// ---- actions ----

// actionFunc performs one change and returns a success message and where to
// go next; an error is shown to the admin.
type actionFunc func(r *http.Request, req request) (message, redirect string, err error)

func (s *Server) action(do actionFunc) authedHandler {
	return func(w http.ResponseWriter, r *http.Request, req request) {
		message, redirect, err := do(r, req)
		if redirect == "" {
			redirect = "/"
		}
		addr, _ := clientAddr(r)
		if err != nil {
			setFlash(w, r, err.Error(), true)
		} else {
			s.store.Audit(req.admin.Username, message, addr.String())
			setFlash(w, r, message, false)
		}
		http.Redirect(w, r, redirect, http.StatusSeeOther)
	}
}

func userRedirect(username string) string {
	return "/user?name=" + urlQueryEscape(username)
}

func positiveAmount(value string) (int, error) {
	amount, err := strconv.Atoi(strings.TrimSpace(value))
	if err != nil || amount <= 0 || amount > 1_000_000_000 {
		return 0, errors.New("gold amount must be a positive whole number")
	}
	return amount, nil
}

func (s *Server) addUser(r *http.Request, _ request) (string, string, error) {
	username := strings.TrimSpace(r.PostFormValue("username"))
	if err := adminops.AddUser(s.cfg.UsersDB, username, r.PostFormValue("password")); err != nil {
		return "", "/users", err
	}
	return fmt.Sprintf("Added user %q.", username), "/users", nil
}

func (s *Server) resetPassword(r *http.Request, _ request) (string, string, error) {
	username := r.PostFormValue("username")
	if err := adminops.ResetPassword(s.cfg.UsersDB, username, r.PostFormValue("password")); err != nil {
		return "", userRedirect(username), err
	}
	return fmt.Sprintf("Reset the password of %q and signed them out everywhere.", username), userRedirect(username), nil
}

func (s *Server) renameUser(r *http.Request, _ request) (string, string, error) {
	oldName := strings.TrimSpace(r.PostFormValue("username"))
	newName := strings.TrimSpace(r.PostFormValue("new_username"))
	if err := adminuser.Rename(s.cfg.UsersDB, s.cfg.EmailDBPath, oldName, newName); err != nil {
		return "", userRedirect(oldName), err
	}
	return fmt.Sprintf("Renamed %q to %q.", oldName, newName), userRedirect(newName), nil
}

func (s *Server) removeUser(r *http.Request, _ request) (string, string, error) {
	username := r.PostFormValue("username")
	if r.PostFormValue("confirm") != username {
		return "", userRedirect(username), errors.New("type the username exactly to confirm removal")
	}
	if err := adminops.RemoveUser(s.cfg.UsersDB, username); err != nil {
		return "", userRedirect(username), err
	}
	return fmt.Sprintf("Removed user %q.", username), "/users", nil
}

func (s *Server) revokeSessions(r *http.Request, _ request) (string, string, error) {
	username := r.PostFormValue("username")
	count, err := adminops.RevokeSessions(s.cfg.UsersDB, username)
	if err != nil {
		return "", userRedirect(username), err
	}
	return fmt.Sprintf("Signed %q out of %d session(s).", username, count), userRedirect(username), nil
}

func (s *Server) unlockUser(r *http.Request, _ request) (string, string, error) {
	username := r.PostFormValue("username")
	cleared, err := adminops.UnlockLogin(s.cfg.UsersDB, username)
	if err != nil {
		return "", userRedirect(username), err
	}
	if !cleared {
		return fmt.Sprintf("%q had no failed sign-in attempts.", username), userRedirect(username), nil
	}
	return fmt.Sprintf("Cleared the sign-in lockout of %q.", username), userRedirect(username), nil
}

func (s *Server) changeGold(r *http.Request, _ request) (string, string, error) {
	username := r.PostFormValue("username")
	amount, err := positiveAmount(r.PostFormValue("amount"))
	if err != nil {
		return "", userRedirect(username), err
	}
	var balance int
	verb := "Added"
	if r.PostFormValue("direction") == "remove" {
		verb = "Removed"
		balance, err = adminops.DeductGold(s.cfg.UsersDB, username, amount)
	} else {
		balance, err = adminops.GiveGold(s.cfg.UsersDB, username, amount)
	}
	if err != nil {
		return "", userRedirect(username), err
	}
	return fmt.Sprintf("%s %d gold for %q. New balance: %d.", verb, amount, username, balance), userRedirect(username), nil
}

func (s *Server) removeFromLeaderboard(r *http.Request, _ request) (string, string, error) {
	username := r.PostFormValue("username")
	section, err := adminops.RemoveFromLeaderboardSection(s.cfg.UsersDB, username, r.PostFormValue("section"))
	if err != nil {
		return "", userRedirect(username), err
	}
	return fmt.Sprintf("Removed %q from the Jaylive leaderboard section: %s.", username, section.Name), userRedirect(username), nil
}

func (s *Server) musicDB() (*sql.DB, error) {
	if s.cfg.MusicDB == nil {
		return nil, errors.New("the music library is not available")
	}
	return s.cfg.MusicDB, nil
}

func (s *Server) renameTrack(r *http.Request, _ request) (string, string, error) {
	db, err := s.musicDB()
	if err != nil {
		return "", "/music", err
	}
	title := strings.TrimSpace(r.PostFormValue("title"))
	if err := adminops.RenameTrack(db, r.PostFormValue("id"), title); err != nil {
		return "", "/music", err
	}
	return fmt.Sprintf("Renamed track to %q.", title), "/music", nil
}

func (s *Server) removeTrack(r *http.Request, _ request) (string, string, error) {
	db, err := s.musicDB()
	if err != nil {
		return "", "/music", err
	}
	if r.PostFormValue("confirm") != "yes" {
		return "", "/music", errors.New("tick the box to confirm removing the track")
	}
	id := r.PostFormValue("id")
	if err := adminops.RemoveTrack(db, s.cfg.MusicUploadDir, id); err != nil {
		return "", "/music", err
	}
	return fmt.Sprintf("Removed track %s and its MP3 file.", id), "/music", nil
}

func (s *Server) clearChat(r *http.Request, _ request) (string, string, error) {
	if r.PostFormValue("confirm") != "DELETE" {
		return "", "/site", errors.New(`type DELETE to confirm clearing the chat history`)
	}
	deleted, err := adminops.DeleteChatHistory(s.cfg.UsersDB)
	if err != nil {
		return "", "/site", err
	}
	return fmt.Sprintf("Deleted %d chat messages.", deleted), "/site", nil
}

func (s *Server) resetLeaderboards(r *http.Request, _ request) (string, string, error) {
	if r.PostFormValue("confirm") != "RESET" {
		return "", "/site", errors.New(`type RESET to confirm resetting the leaderboards`)
	}
	deleted, err := adminops.ResetLeaderboards(s.cfg.UsersDB)
	if err != nil {
		return "", "/site", err
	}
	return fmt.Sprintf("Reset the Jaylive leaderboards (%d rows).", deleted), "/site", nil
}

func (s *Server) addAdmin(r *http.Request, _ request) (string, string, error) {
	username := strings.TrimSpace(r.PostFormValue("username"))
	if r.PostFormValue("password") != r.PostFormValue("confirm") {
		return "", "/admins", errors.New("the two passwords don't match")
	}
	if err := s.store.CreateAdmin(username, r.PostFormValue("password")); err != nil {
		return "", "/admins", err
	}
	return fmt.Sprintf("Added dashboard admin %q.", username), "/admins", nil
}

func (s *Server) removeAdmin(r *http.Request, req request) (string, string, error) {
	id, err := strconv.ParseInt(r.PostFormValue("id"), 10, 64)
	if err != nil {
		return "", "/admins", errors.New("unknown dashboard admin")
	}
	if id == req.admin.ID {
		return "", "/admins", errors.New("you can't remove your own account while signed in to it")
	}
	if err := s.store.RemoveAdmin(id); err != nil {
		return "", "/admins", err
	}
	return "Removed a dashboard admin.", "/admins", nil
}

func (s *Server) changeOwnPassword(r *http.Request, req request) (string, string, error) {
	next := r.PostFormValue("password")
	if next != r.PostFormValue("confirm") {
		return "", "/admins", errors.New("the two new passwords don't match")
	}
	if err := s.store.ChangePassword(req.admin, r.PostFormValue("current"), next, hashToken(req.token)); err != nil {
		return "", "/admins", err
	}
	return "Changed your dashboard password and signed out your other sessions.", "/admins", nil
}

// ---- pages ----

func (s *Server) overviewPage(w http.ResponseWriter, r *http.Request, req request) {
	o, err := s.overview()
	if err != nil {
		s.serverError(w, err)
		return
	}
	if locked, err := adminops.LockedOutUsers(s.cfg.UsersDB); err == nil {
		o.LockedOut = len(locked)
	}
	audit, err := s.store.RecentAudit(15)
	if err != nil {
		s.serverError(w, err)
		return
	}
	s.render(w, r, "overview", "Overview", &req, struct {
		Stats overview
		Audit []AuditEntry
	}{o, audit})
}

type userRow struct {
	adminops.UserSummary
	Locked bool
}

func (s *Server) usersPage(w http.ResponseWriter, r *http.Request, req request) {
	users, err := adminops.ListUsers(s.cfg.UsersDB)
	if err != nil {
		s.serverError(w, err)
		return
	}
	locked, err := adminops.LockedOutUsers(s.cfg.UsersDB)
	if err != nil {
		s.serverError(w, err)
		return
	}
	query := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("q")))
	rows := make([]userRow, 0, len(users))
	for _, user := range users {
		if query != "" && !strings.Contains(strings.ToLower(user.Username), query) {
			continue
		}
		rows = append(rows, userRow{UserSummary: user, Locked: locked[strings.ToLower(user.Username)]})
	}
	s.render(w, r, "users", "Users", &req, struct {
		Users []userRow
		Query string
		Total int
	}{rows, r.URL.Query().Get("q"), len(users)})
}

func (s *Server) userPage(w http.ResponseWriter, r *http.Request, req request) {
	name := r.URL.Query().Get("name")
	users, err := adminops.ListUsers(s.cfg.UsersDB)
	if err != nil {
		s.serverError(w, err)
		return
	}
	locked, err := adminops.LockedOutUsers(s.cfg.UsersDB)
	if err != nil {
		s.serverError(w, err)
		return
	}
	for _, user := range users {
		if user.Username == name {
			s.render(w, r, "user", user.Username, &req, struct {
				User     userRow
				Sections []adminops.LeaderboardSection
			}{userRow{user, locked[strings.ToLower(user.Username)]}, adminops.LeaderboardSections})
			return
		}
	}
	setFlash(w, r, fmt.Sprintf("User %q does not exist.", name), true)
	http.Redirect(w, r, "/users", http.StatusSeeOther)
}

func (s *Server) musicPage(w http.ResponseWriter, r *http.Request, req request) {
	var tracks []adminops.Track
	var unavailable bool
	if db, err := s.musicDB(); err != nil {
		unavailable = true
	} else if tracks, err = adminops.ListTracks(db); err != nil {
		s.serverError(w, err)
		return
	}
	s.render(w, r, "music", "Music", &req, struct {
		Tracks      []adminops.Track
		Unavailable bool
	}{tracks, unavailable})
}

func (s *Server) sitePage(w http.ResponseWriter, r *http.Request, req request) {
	s.render(w, r, "site", "Site tools", &req, nil)
}

func (s *Server) adminsPage(w http.ResponseWriter, r *http.Request, req request) {
	admins, err := s.store.Admins()
	if err != nil {
		s.serverError(w, err)
		return
	}
	s.render(w, r, "admins", "Dashboard admins", &req, struct {
		Admins []Admin
		SelfID int64
	}{admins, req.admin.ID})
}

// ---- formatting ----

func formatBytes(value any) string {
	var n float64
	switch v := value.(type) {
	case int64:
		n = float64(v)
	case uint64:
		n = float64(v)
	case int:
		n = float64(v)
	}
	units := []string{"B", "KB", "MB", "GB", "TB"}
	unit := 0
	for n >= 1024 && unit < len(units)-1 {
		n /= 1024
		unit++
	}
	if unit == 0 {
		return fmt.Sprintf("%.0f %s", n, units[unit])
	}
	return fmt.Sprintf("%.1f %s", n, units[unit])
}

func formatDuration(d time.Duration) string {
	d = d.Round(time.Second)
	days := d / (24 * time.Hour)
	d -= days * 24 * time.Hour
	hours := d / time.Hour
	d -= hours * time.Hour
	minutes := d / time.Minute
	seconds := (d - minutes*time.Minute) / time.Second
	switch {
	case days > 0:
		return fmt.Sprintf("%dd %dh", days, hours)
	case hours > 0:
		return fmt.Sprintf("%dh %dm", hours, minutes)
	case minutes > 0:
		return fmt.Sprintf("%dm %ds", minutes, seconds)
	default:
		return fmt.Sprintf("%ds", seconds)
	}
}

func urlQueryEscape(value string) string {
	return url.QueryEscape(value)
}
