package handlers

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"jaylub/internal/auth"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Relic trade offers in the global chat. The offered relics leave the seller's
// inventory when the offer is posted (escrow) and go either to whoever accepts
// it, or back to the seller on cancel or expiry.

const relicTradeLifetime = 7 * 24 * time.Hour

var (
	errRelicTradeNotFound  = errors.New("Trade offer not found.")
	errOwnRelicTrade       = errors.New("You cannot accept your own trade offer.")
	errRelicTradeNotForYou = errors.New("This trade offer is for another user.")
	errRelicTradeClosed    = errors.New("This trade offer is no longer open.")
	errRelicTradeExpired   = errors.New("This trade offer has expired.")
	errNotRelicTradeSeller = errors.New("Only the seller can cancel this trade offer.")
	errInvalidRelicTrade   = errors.New("Invalid trade offer.")
)

type ChatRelicTrade struct {
	ID                 int64  `json:"id"`
	Event              string `json:"event"` // "offer" on the offer card, "resolved" on the accept/cancel message
	SellerUsername     string `json:"sellerUsername"`
	TargetUsername     string `json:"targetUsername,omitempty"`
	OfferRelic         string `json:"offerRelic"`
	OfferTier          int    `json:"offerTier"`
	OfferCount         int    `json:"offerCount"`
	WantRelic          string `json:"wantRelic,omitempty"`
	WantTier           int    `json:"wantTier"`
	WantCount          int    `json:"wantCount"`
	WantGold           int    `json:"wantGold"`
	Status             string `json:"status"`
	ResolvedByUsername string `json:"resolvedByUsername,omitempty"`
}

type relicTradeRequest struct {
	OfferRelic   string `json:"offerRelic"`
	OfferTier    int    `json:"offerTier"`
	OfferCount   int    `json:"offerCount"`
	WantRelic    string `json:"wantRelic"`
	WantTier     int    `json:"wantTier"`
	WantCount    int    `json:"wantCount"`
	WantGold     int    `json:"wantGold"`
	TargetUserID int64  `json:"targetUserId"`
}

func (req *relicTradeRequest) normalize() error {
	req.OfferRelic = strings.TrimSpace(req.OfferRelic)
	req.WantRelic = strings.TrimSpace(req.WantRelic)
	if validRelicStack(req.OfferRelic, req.OfferTier) != nil || req.OfferCount < 1 || req.OfferCount > relicMaxStackChange {
		return errInvalidRelicTrade
	}
	if req.WantRelic == "" {
		req.WantTier = 0
		req.WantCount = 0
	} else if validRelicStack(req.WantRelic, req.WantTier) != nil || req.WantCount < 1 || req.WantCount > relicMaxStackChange {
		return errInvalidRelicTrade
	}
	if req.WantGold < 0 || req.WantGold > chatMaxGiftAmount {
		return errInvalidRelicTrade
	}
	if req.TargetUserID < 0 {
		return errInvalidRelicTrade
	}
	return nil
}

func relicStackLabel(id string, tier, count int) string {
	name := id
	if relic, ok := relicByID(id); ok {
		name = relic.Name
	}
	tierName := "?"
	if tier >= 0 && tier < len(relicTiers) {
		tierName = relicTiers[tier].Name
	}
	return fmt.Sprintf("%d× %s (%s)", count, name, tierName)
}

func relicTradeAskLabel(trade ChatRelicTrade) string {
	parts := make([]string, 0, 2)
	if trade.WantRelic != "" && trade.WantCount > 0 {
		parts = append(parts, relicStackLabel(trade.WantRelic, trade.WantTier, trade.WantCount))
	}
	if trade.WantGold > 0 {
		parts = append(parts, fmt.Sprintf("%d gold", trade.WantGold))
	}
	if len(parts) == 0 {
		return "free"
	}
	return strings.Join(parts, " + ")
}

// RelicInventory returns what the trade dialog needs: the user's relics, the
// catalog and their gold.
func (s *ChatService) RelicInventory(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	user, ok := auth.UserFromContext(r.Context())
	if !ok {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	stacks, err := relicInventory(s.db, user.ID)
	if err != nil {
		http.Error(w, "Could not load relics.", http.StatusInternalServerError)
		return
	}
	var gold int
	if err := s.db.QueryRow(`SELECT gold FROM game_profiles WHERE user_id = ?`, user.ID).Scan(&gold); err != nil && !errors.Is(err, sql.ErrNoRows) {
		http.Error(w, "Could not load relics.", http.StatusInternalServerError)
		return
	}
	s.writeJSON(w, map[string]any{
		"relics":       stacks,
		"relicCatalog": relicCatalogState(),
		"gold":         gold,
	})
}

func (s *ChatService) CreateRelicTrade(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	if !sameOriginRequest(r) {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}
	user, ok := auth.UserFromContext(r.Context())
	if !ok {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	var payload relicTradeRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2048)).Decode(&payload); err != nil {
		http.Error(w, "Invalid trade offer.", http.StatusBadRequest)
		return
	}
	if err := payload.normalize(); err != nil {
		http.Error(w, "Invalid trade offer.", http.StatusBadRequest)
		return
	}
	if payload.TargetUserID == user.ID {
		http.Error(w, "Choose another user for this trade.", http.StatusBadRequest)
		return
	}
	rateKey := strconv.FormatInt(user.ID, 10) + ":trade"
	if !s.allowPost(rateKey) {
		http.Error(w, "Please wait before posting another trade.", http.StatusTooManyRequests)
		return
	}
	response, err := s.createRelicTrade(user, payload)
	if err != nil {
		s.releasePost(rateKey)
		switch {
		case errors.Is(err, errNotEnoughRelics):
			http.Error(w, "You don't have that many of this relic.", http.StatusBadRequest)
		case errors.Is(err, errInvalidGiftRecipient):
			http.Error(w, "That user is not available.", http.StatusBadRequest)
		default:
			http.Error(w, "Could not post trade offer.", http.StatusInternalServerError)
		}
		return
	}
	s.writeJSON(w, response)
}

func (s *ChatService) createRelicTrade(user auth.User, req relicTradeRequest) (map[string]any, error) {
	s.tradeMu.Lock()
	defer s.tradeMu.Unlock()

	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	// Escrow first: it is a write, so the transaction holds the write lock before any read.
	if err := takeRelic(tx, user.ID, req.OfferRelic, req.OfferTier, req.OfferCount); err != nil {
		return nil, err
	}

	var targetUserID any
	var targetUsername any
	targetName := ""
	if req.TargetUserID > 0 {
		err := tx.QueryRow(`SELECT username FROM users WHERE id = ? AND id != ?`, req.TargetUserID, user.ID).Scan(&targetName)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, errInvalidGiftRecipient
		}
		if err != nil {
			return nil, err
		}
		targetUserID = req.TargetUserID
		targetUsername = targetName
	}

	trade := ChatRelicTrade{
		Event:          "offer",
		SellerUsername: user.Username,
		TargetUsername: targetName,
		OfferRelic:     req.OfferRelic,
		OfferTier:      req.OfferTier,
		OfferCount:     req.OfferCount,
		WantRelic:      req.WantRelic,
		WantTier:       req.WantTier,
		WantCount:      req.WantCount,
		WantGold:       req.WantGold,
		Status:         "open",
	}
	messageText := fmt.Sprintf("%s offers %s for %s.", user.Username, relicStackLabel(req.OfferRelic, req.OfferTier, req.OfferCount), relicTradeAskLabel(trade))
	if targetName != "" {
		messageText = fmt.Sprintf("%s offers %s to %s for %s.", user.Username, relicStackLabel(req.OfferRelic, req.OfferTier, req.OfferCount), targetName, relicTradeAskLabel(trade))
	}

	now := time.Now().UTC().Format(time.RFC3339)
	messageResult, err := tx.Exec(`INSERT INTO chat_messages (username, message, timestamp) VALUES (?, ?, ?)`, user.Username, messageText, now)
	if err != nil {
		return nil, err
	}
	messageID, err := messageResult.LastInsertId()
	if err != nil {
		return nil, err
	}

	var wantRelic any
	var wantTier any
	if req.WantRelic != "" {
		wantRelic = req.WantRelic
		wantTier = req.WantTier
	}
	tradeResult, err := tx.Exec(`
		INSERT INTO game_relic_trades (
			message_id, seller_user_id, seller_username, target_user_id, target_username,
			offer_relic_id, offer_tier, offer_count, want_relic_id, want_tier, want_count, want_gold,
			status, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'open', ?)
	`, messageID, user.ID, user.Username, targetUserID, targetUsername,
		req.OfferRelic, req.OfferTier, req.OfferCount, wantRelic, wantTier, req.WantCount, req.WantGold, now)
	if err != nil {
		return nil, err
	}
	trade.ID, err = tradeResult.LastInsertId()
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}

	return map[string]any{
		"message": ChatMessage{
			ID:         messageID,
			Username:   user.Username,
			Message:    messageText,
			Timestamp:  now,
			RelicTrade: &trade,
		},
	}, nil
}

func (s *ChatService) AcceptRelicTrade(w http.ResponseWriter, r *http.Request) {
	s.resolveRelicTradeHandler(w, r, s.acceptRelicTrade)
}

func (s *ChatService) CancelRelicTrade(w http.ResponseWriter, r *http.Request) {
	s.resolveRelicTradeHandler(w, r, s.cancelRelicTrade)
}

func (s *ChatService) resolveRelicTradeHandler(w http.ResponseWriter, r *http.Request, resolve func(auth.User, int64) (map[string]any, error)) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	if !sameOriginRequest(r) {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}
	user, ok := auth.UserFromContext(r.Context())
	if !ok {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	var payload struct {
		TradeID int64 `json:"tradeId"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2048)).Decode(&payload); err != nil || payload.TradeID <= 0 {
		http.Error(w, "Invalid trade offer.", http.StatusBadRequest)
		return
	}
	response, err := resolve(user, payload.TradeID)
	if err != nil {
		switch {
		case errors.Is(err, errRelicTradeNotFound):
			http.Error(w, err.Error(), http.StatusNotFound)
		case errors.Is(err, errOwnRelicTrade), errors.Is(err, errRelicTradeNotForYou), errors.Is(err, errNotRelicTradeSeller):
			http.Error(w, err.Error(), http.StatusForbidden)
		case errors.Is(err, errRelicTradeClosed):
			http.Error(w, err.Error(), http.StatusConflict)
		case errors.Is(err, errRelicTradeExpired):
			http.Error(w, err.Error(), http.StatusGone)
		case errors.Is(err, errInsufficientGiftCoins):
			http.Error(w, "You don't have enough gold for this trade.", http.StatusBadRequest)
		case errors.Is(err, errNotEnoughRelics):
			http.Error(w, "You don't have the relics this trade asks for.", http.StatusBadRequest)
		default:
			http.Error(w, "Could not complete the trade.", http.StatusInternalServerError)
		}
		return
	}
	s.writeJSON(w, response)
}

// lockRelicTrades makes a no-op write so the transaction holds SQLite's write
// lock before it reads anything. In WAL mode a transaction that reads first and
// writes later fails with "database is locked" (busy_timeout can't retry it) if
// another connection committed in between; every write path here starts with
// a write for that reason, like the coin gift code does.
func lockRelicTrades(tx *sql.Tx, tradeID int64) error {
	_, err := tx.Exec(`UPDATE game_relic_trades SET status = status WHERE id = ?`, tradeID)
	return err
}

type relicTradeRow struct {
	trade        ChatRelicTrade
	sellerUserID int64
	targetUserID sql.NullInt64
	createdAt    time.Time
}

func loadRelicTradeRow(tx *sql.Tx, tradeID int64) (relicTradeRow, error) {
	var row relicTradeRow
	var targetUsername, wantRelic, resolvedBy sql.NullString
	var wantTier sql.NullInt64
	var createdAt string
	err := tx.QueryRow(`
		SELECT id, seller_user_id, seller_username, target_user_id, target_username,
			offer_relic_id, offer_tier, offer_count, want_relic_id, want_tier, want_count, want_gold,
			status, resolved_by_username, created_at
		FROM game_relic_trades
		WHERE id = ?
	`, tradeID).Scan(
		&row.trade.ID, &row.sellerUserID, &row.trade.SellerUsername, &row.targetUserID, &targetUsername,
		&row.trade.OfferRelic, &row.trade.OfferTier, &row.trade.OfferCount, &wantRelic, &wantTier, &row.trade.WantCount, &row.trade.WantGold,
		&row.trade.Status, &resolvedBy, &createdAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return row, errRelicTradeNotFound
	}
	if err != nil {
		return row, err
	}
	row.trade.TargetUsername = targetUsername.String
	row.trade.WantRelic = wantRelic.String
	row.trade.WantTier = int(wantTier.Int64)
	row.trade.ResolvedByUsername = resolvedBy.String
	row.createdAt, err = time.Parse(time.RFC3339, createdAt)
	return row, err
}

// closeRelicTrade moves an open trade to its final status. The status guard
// makes sure only one accept or cancel can ever win.
func closeRelicTrade(tx *sql.Tx, tradeID int64, status string, user auth.User) error {
	result, err := tx.Exec(`
		UPDATE game_relic_trades
		SET status = ?, resolved_by_user_id = ?, resolved_by_username = ?
		WHERE id = ? AND status = 'open'
	`, status, user.ID, user.Username, tradeID)
	if err != nil {
		return err
	}
	updated, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if updated != 1 {
		return errRelicTradeClosed
	}
	return nil
}

func ensureGameProfile(tx *sql.Tx, userID int64, username string) error {
	_, err := tx.Exec(`
		INSERT INTO game_profiles (user_id, username)
		VALUES (?, ?)
		ON CONFLICT(user_id) DO NOTHING
	`, userID, username)
	return err
}

func (s *ChatService) acceptRelicTrade(user auth.User, tradeID int64) (map[string]any, error) {
	s.tradeMu.Lock()
	defer s.tradeMu.Unlock()

	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	if err := lockRelicTrades(tx, tradeID); err != nil {
		return nil, err
	}
	row, err := loadRelicTradeRow(tx, tradeID)
	if err != nil {
		return nil, err
	}
	if row.trade.Status != "open" {
		return nil, errRelicTradeClosed
	}
	if time.Now().UTC().After(row.createdAt.Add(relicTradeLifetime)) {
		return nil, errRelicTradeExpired
	}
	if row.sellerUserID == user.ID {
		return nil, errOwnRelicTrade
	}
	if row.targetUserID.Valid && row.targetUserID.Int64 != user.ID {
		return nil, errRelicTradeNotForYou
	}
	if err := closeRelicTrade(tx, tradeID, "accepted", user); err != nil {
		return nil, err
	}

	if row.trade.WantGold > 0 {
		if err := ensureGameProfile(tx, user.ID, user.Username); err != nil {
			return nil, err
		}
		result, err := tx.Exec(`UPDATE game_profiles SET gold = gold - ? WHERE user_id = ? AND gold >= ?`, row.trade.WantGold, user.ID, row.trade.WantGold)
		if err != nil {
			return nil, err
		}
		if updated, err := result.RowsAffected(); err != nil || updated != 1 {
			return nil, errInsufficientGiftCoins
		}
		if err := ensureGameProfile(tx, row.sellerUserID, row.trade.SellerUsername); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(`UPDATE game_profiles SET gold = gold + ? WHERE user_id = ?`, row.trade.WantGold, row.sellerUserID); err != nil {
			return nil, err
		}
	}
	if row.trade.WantRelic != "" && row.trade.WantCount > 0 {
		if err := takeRelic(tx, user.ID, row.trade.WantRelic, row.trade.WantTier, row.trade.WantCount); err != nil {
			return nil, err
		}
		if err := addRelic(tx, row.sellerUserID, row.trade.WantRelic, row.trade.WantTier, row.trade.WantCount); err != nil {
			return nil, err
		}
	}
	if err := addRelic(tx, user.ID, row.trade.OfferRelic, row.trade.OfferTier, row.trade.OfferCount); err != nil {
		return nil, err
	}

	messageText := fmt.Sprintf("%s accepted %s's trade: %s for %s.", user.Username, row.trade.SellerUsername,
		relicStackLabel(row.trade.OfferRelic, row.trade.OfferTier, row.trade.OfferCount), relicTradeAskLabel(row.trade))
	return s.finishRelicTrade(tx, user, row.trade, "accepted", messageText)
}

func (s *ChatService) cancelRelicTrade(user auth.User, tradeID int64) (map[string]any, error) {
	s.tradeMu.Lock()
	defer s.tradeMu.Unlock()

	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	if err := lockRelicTrades(tx, tradeID); err != nil {
		return nil, err
	}
	row, err := loadRelicTradeRow(tx, tradeID)
	if err != nil {
		return nil, err
	}
	if row.sellerUserID != user.ID {
		return nil, errNotRelicTradeSeller
	}
	if row.trade.Status != "open" {
		return nil, errRelicTradeClosed
	}
	if err := closeRelicTrade(tx, tradeID, "cancelled", user); err != nil {
		return nil, err
	}
	if err := addRelic(tx, user.ID, row.trade.OfferRelic, row.trade.OfferTier, row.trade.OfferCount); err != nil {
		return nil, err
	}
	messageText := fmt.Sprintf("%s cancelled their trade offer of %s.", user.Username,
		relicStackLabel(row.trade.OfferRelic, row.trade.OfferTier, row.trade.OfferCount))
	return s.finishRelicTrade(tx, user, row.trade, "cancelled", messageText)
}

func (s *ChatService) finishRelicTrade(tx *sql.Tx, user auth.User, trade ChatRelicTrade, status, messageText string) (map[string]any, error) {
	now := time.Now().UTC().Format(time.RFC3339)
	messageResult, err := tx.Exec(`INSERT INTO chat_messages (username, message, timestamp) VALUES (?, ?, ?)`, user.Username, messageText, now)
	if err != nil {
		return nil, err
	}
	messageID, err := messageResult.LastInsertId()
	if err != nil {
		return nil, err
	}
	if _, err := tx.Exec(`UPDATE game_relic_trades SET resolve_message_id = ? WHERE id = ?`, messageID, trade.ID); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	trade.Event = "resolved"
	trade.Status = status
	trade.ResolvedByUsername = user.Username
	return map[string]any{
		"message": ChatMessage{
			ID:         messageID,
			Username:   user.Username,
			Message:    messageText,
			Timestamp:  now,
			RelicTrade: &trade,
		},
	}, nil
}

// expireRelicTrades returns the escrow of open offers older than the trade
// lifetime and drops finished trades whose chat messages are gone. It runs
// inside the chat cleanup transaction, before anything there reads, and only
// writes (see lockRelicTrades). The refund and the status change use the same
// cutoff in one transaction, so each offer is refunded exactly once.
func expireRelicTrades(tx *sql.Tx, now time.Time) error {
	cutoff := now.Add(-relicTradeLifetime).Format(time.RFC3339)
	if _, err := tx.Exec(`
		INSERT INTO game_relics (user_id, relic_id, tier, count, updated_at)
		SELECT seller_user_id, offer_relic_id, offer_tier, SUM(offer_count), ?
		FROM game_relic_trades
		WHERE status = 'open' AND created_at < ?
		GROUP BY seller_user_id, offer_relic_id, offer_tier
		ON CONFLICT(user_id, relic_id, tier) DO UPDATE SET
			count = game_relics.count + excluded.count,
			updated_at = excluded.updated_at
	`, now.Format(time.RFC3339), cutoff); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE game_relic_trades SET status = 'expired' WHERE status = 'open' AND created_at < ?`, cutoff); err != nil {
		return err
	}
	_, err := tx.Exec(`
		DELETE FROM game_relic_trades
		WHERE status != 'open' AND message_id NOT IN (SELECT id FROM chat_messages)
	`)
	return err
}

// loadRelicTradeEvents attaches trade data to offer cards and to the messages
// that resolved them, mirroring loadGiftEvents.
func (s *ChatService) loadRelicTradeEvents(messages []ChatMessage) error {
	if len(messages) == 0 {
		return nil
	}

	messageIndexes := make(map[int64]int, len(messages))
	placeholders := make([]string, len(messages))
	args := make([]any, 0, len(messages)*2)
	for index := range messages {
		messageIndexes[messages[index].ID] = index
		placeholders[index] = "?"
		args = append(args, messages[index].ID)
	}
	args = append(args, args[:len(messages)]...)
	inList := strings.Join(placeholders, ",")

	rows, err := s.db.Query(`
		SELECT message_id, id, seller_username, COALESCE(target_username, ''),
			offer_relic_id, offer_tier, offer_count, COALESCE(want_relic_id, ''), COALESCE(want_tier, 0), want_count, want_gold,
			status, COALESCE(resolved_by_username, ''), created_at, 'offer'
		FROM game_relic_trades
		WHERE message_id IN (`+inList+`)
		UNION ALL
		SELECT resolve_message_id, id, seller_username, COALESCE(target_username, ''),
			offer_relic_id, offer_tier, offer_count, COALESCE(want_relic_id, ''), COALESCE(want_tier, 0), want_count, want_gold,
			status, COALESCE(resolved_by_username, ''), created_at, 'resolved'
		FROM game_relic_trades
		WHERE resolve_message_id IN (`+inList+`)
	`, args...)
	if err != nil {
		return err
	}
	defer rows.Close()

	now := time.Now().UTC()
	for rows.Next() {
		var messageID int64
		var trade ChatRelicTrade
		var createdAt string
		if err := rows.Scan(
			&messageID, &trade.ID, &trade.SellerUsername, &trade.TargetUsername,
			&trade.OfferRelic, &trade.OfferTier, &trade.OfferCount, &trade.WantRelic, &trade.WantTier, &trade.WantCount, &trade.WantGold,
			&trade.Status, &trade.ResolvedByUsername, &createdAt, &trade.Event,
		); err != nil {
			return err
		}
		if trade.Status == "open" {
			created, err := time.Parse(time.RFC3339, createdAt)
			if err != nil {
				return err
			}
			// The cleanup sweep refunds it shortly; show it as expired already.
			if now.After(created.Add(relicTradeLifetime)) {
				trade.Status = "expired"
			}
		}
		if index, exists := messageIndexes[messageID]; exists {
			trade := trade
			messages[index].RelicTrade = &trade
		}
	}
	return rows.Err()
}
