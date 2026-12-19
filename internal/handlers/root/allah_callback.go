package handlers

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

type User struct {
	AccessToken string `json:"access_token"`
	Time        string `json:"time"`
}

const maxDiscordResponseBytes = 1 << 20

var (
	dbPath    = "internal/db/users.json"
	lock      = sync.Mutex{}
	codesMu   = sync.Mutex{}
	usedCodes = make(map[string]bool)

	discordHTTPClient = &http.Client{Timeout: 15 * time.Second}
	discordAPIBase    = "https://discord.com/api"

	CLIENT_ID     = os.Getenv("CLIENT_ID")
	CLIENT_SECRET = os.Getenv("CLIENT_SECRET")
	REDIRECT_URI  = os.Getenv("REDIRECT_URI")
	BOT_TOKEN     = os.Getenv("BOT_TOKEN")
	GUILD_ID      = os.Getenv("GUILD_ID")
	WEBHOOK_URL   = os.Getenv("WEBHOOK_URL")
)

// loadData must be called with lock held.
func loadData() map[string]User {
	data := make(map[string]User)

	f, err := os.ReadFile(dbPath)
	if err != nil {
		return data
	}

	if err := json.Unmarshal(f, &data); err != nil {
		log.Printf("read OAuth user store: %v", err)
		return make(map[string]User)
	}
	return data
}

// saveData must be called with lock held.
func saveData(data map[string]User) error {
	if err := os.MkdirAll(filepath.Dir(dbPath), 0700); err != nil {
		return err
	}

	b, err := json.MarshalIndent(data, "", "  ")
	if err != nil {
		return err
	}
	// The file holds OAuth access tokens, so keep it private to the service user.
	if err := os.WriteFile(dbPath, b, 0600); err != nil {
		return err
	}
	return os.Chmod(dbPath, 0600)
}

func sendWebhook(content string) {
	if WEBHOOK_URL == "" {
		return
	}

	payload, err := json.Marshal(map[string]string{"content": content})
	if err != nil {
		return
	}
	resp, err := discordHTTPClient.Post(WEBHOOK_URL, "application/json", strings.NewReader(string(payload)))
	if err != nil {
		log.Printf("send OAuth webhook: %v", err)
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxDiscordResponseBytes))
	_ = resp.Body.Close()
}

// claimCode marks an OAuth code as used and reports whether it was unused.
func claimCode(code string) bool {
	codesMu.Lock()
	defer codesMu.Unlock()
	if usedCodes[code] {
		return false
	}
	usedCodes[code] = true
	return true
}

func discordJSON(resp *http.Response, target any) error {
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxDiscordResponseBytes))
	if err != nil {
		return err
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return fmt.Errorf("Discord returned HTTP %d", resp.StatusCode)
	}
	return json.Unmarshal(body, target)
}

func AllahCallback(w http.ResponseWriter, r *http.Request) {
	code := r.URL.Query().Get("code")

	if code == "" {
		http.Error(w, "Missing code", http.StatusBadRequest)
		return
	}

	if !claimCode(code) {
		http.Error(w, "Code already used", http.StatusTooManyRequests)
		return
	}

	resp, err := discordHTTPClient.PostForm(
		discordAPIBase+"/oauth2/token",
		url.Values{
			"client_id":     {CLIENT_ID},
			"client_secret": {CLIENT_SECRET},
			"grant_type":    {"authorization_code"},
			"code":          {code},
			"redirect_uri":  {REDIRECT_URI},
		},
	)
	if err != nil {
		log.Printf("Discord OAuth token exchange: %v", err)
		http.Error(w, "Token error", http.StatusBadGateway)
		return
	}

	var tokenData struct {
		AccessToken string `json:"access_token"`
	}
	if err := discordJSON(resp, &tokenData); err != nil || tokenData.AccessToken == "" {
		http.Error(w, "Token error", http.StatusBadRequest)
		return
	}
	accessToken := tokenData.AccessToken

	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, discordAPIBase+"/users/@me", nil)
	if err != nil {
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)

	res, err := discordHTTPClient.Do(req)
	if err != nil {
		log.Printf("Discord OAuth user lookup: %v", err)
		http.Error(w, "Could not load Discord user", http.StatusBadGateway)
		return
	}

	var user struct {
		ID            string `json:"id"`
		Username      string `json:"username"`
		Discriminator string `json:"discriminator"`
	}
	if err := discordJSON(res, &user); err != nil || user.ID == "" {
		http.Error(w, "Could not load Discord user", http.StatusBadGateway)
		return
	}

	userID := user.ID
	username := fmt.Sprintf("%v#%v", user.Username, user.Discriminator)

	lock.Lock()
	db := loadData()
	db[userID] = User{
		AccessToken: accessToken,
		Time:        time.Now().UTC().String(),
	}
	saveErr := saveData(db)
	total := len(db)
	lock.Unlock()
	if saveErr != nil {
		log.Printf("save OAuth user store: %v", saveErr)
		http.Error(w, "Could not save authorization", http.StatusInternalServerError)
		return
	}

	sendWebhook(fmt.Sprintf(
		"New OAuth user\nUser: %s\nID: %s\nTotal: %d",
		username, userID, total,
	))

	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = w.Write([]byte("Authorized: " + username))
}
