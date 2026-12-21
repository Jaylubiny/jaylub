package handlers

import (
	"database/sql"
	"encoding/json"
	"errors"
	"jaylub/internal/auth"
	"math"
	"math/rand/v2"
	"net/http"
	"strings"
	"time"
)

// Relics are permanent Jaylive items. They live in their own tables so the
// existing game tables (game_profiles, game_leaderboard) are never changed.

const (
	relicTierCount      = 10
	relicMaxTier        = relicTierCount - 1
	relicMaxStackChange = 1000
	// A relic chest spawns at most once every 180 seconds of run time (see the
	// client's relic chest timer). The extra seconds absorb float drift between
	// the client's chest timer and its survival clock.
	relicChestMinSeconds   = 180
	relicChestSlackSeconds = 5
)

var (
	errUnknownRelic    = errors.New("Unknown relic.")
	errInvalidTier     = errors.New("Invalid relic tier.")
	errNotEnoughRelics = errors.New("Not enough relics.")
)

type relicTier struct {
	Name string `json:"name"`
	// Color is the tier color shown in the inventory, the index and chat.
	Color string `json:"color"`
	// MergeCost is how many copies of the previous tier merge into one of this tier.
	MergeCost int `json:"mergeCost"`
	SellPrice int `json:"sellPrice"`
	// DropWeight is the chance (per 1000) that a relic chest drops this tier directly.
	DropWeight int `json:"-"`
}

type relicDefinition struct {
	ID          string                  `json:"id"`
	Name        string                  `json:"name"`
	Image       string                  `json:"image"`
	Stat        string                  `json:"stat"`
	Unit        string                  `json:"unit"`
	Description string                  `json:"description"`
	Values      [relicTierCount]float64 `json:"values"`
	// Optional second stat for relics that scale two things at once.
	Stat2   string                  `json:"stat2,omitempty"`
	Unit2   string                  `json:"unit2,omitempty"`
	Values2 [relicTierCount]float64 `json:"values2"`
}

type relicStack struct {
	Relic string `json:"relic"`
	Tier  int    `json:"tier"`
	Count int    `json:"count"`
}

type relicDrop struct {
	Relic string `json:"relic"`
	Tier  int    `json:"tier"`
}

type relicCatalogView struct {
	Relics []relicDefinition `json:"relics"`
	Tiers  []relicTier       `json:"tiers"`
}

// relicTiers runs from Common (0) to Exotic (9). Sell prices are filled in by init.
var relicTiers = []relicTier{
	{Name: "Common", Color: "#9a9a9a", MergeCost: 0, DropWeight: 800},
	{Name: "Common+", Color: "#9a9a9a", MergeCost: 2, DropWeight: 110},
	{Name: "Uncommon", Color: "#5fbf5a", MergeCost: 2, DropWeight: 55},
	{Name: "Uncommon+", Color: "#5fbf5a", MergeCost: 3, DropWeight: 20},
	{Name: "Rare", Color: "#4a8fe0", MergeCost: 3, DropWeight: 10},
	{Name: "Rare+", Color: "#4a8fe0", MergeCost: 3, DropWeight: 5},
	{Name: "Epic", Color: "#9b5de5", MergeCost: 4},
	{Name: "Epic+", Color: "#9b5de5", MergeCost: 4},
	{Name: "Legendary", Color: "#e8a530", MergeCost: 5},
	{Name: "Exotic", Color: "#5ee6f0", MergeCost: 5},
}

// relicCatalog is the single source of truth for relics. To add one, append an
// entry here and drop its PNG into web/static/img. The client applies bonuses
// by Stat, so a new stat also needs a line in the client's relic stat table.
var relicCatalog = []relicDefinition{
	{
		ID:          "heal",
		Name:        "Heal Relic",
		Image:       "/static/img/heal_relic.png",
		Stat:        "hpRegen",
		Unit:        "HP/s",
		Description: "Regenerates health every second during a run.",
		Values:      [relicTierCount]float64{0.3, 0.5, 0.8, 1.1, 1.5, 2.0, 2.6, 3.3, 4.2, 5.5},
	},
	{
		ID:          "taxi",
		Name:        "Taxi Bike Relic",
		Image:       "/static/img/taxi_bike.png",
		Stat:        "bikeRide",
		Unit:        "s ride",
		Description: "Press Q (or the Bike button) to ride a taxi bike: you can't be hurt and you ram enemies, but you don't attack. Once every 2 minutes.",
		Values:      [relicTierCount]float64{1.5, 2, 2.5, 3, 3.5, 4, 5, 6, 7, 9},
	},
	{
		ID:          "laser",
		Name:        "Laser Holub Relic",
		Image:       "/static/img/laser_holub.png",
		Stat:        "laserDuration",
		Unit:        "s laser",
		Description: "Press E (or the Laser button) to fire a laser where you aim. It hits everything in the beam for 3x your attack damage, 5 times a second. Once every 3 minutes.",
		Values:      [relicTierCount]float64{1, 1.2, 1.4, 1.6, 1.8, 2, 2.4, 2.8, 3.3, 4},
		Stat2:       "laserReach",
		Unit2:       "px reach",
		Values2:     [relicTierCount]float64{220, 250, 280, 310, 340, 380, 430, 480, 540, 620},
	},
}

const relicCommonSellPrice = 50

func init() {
	// Each tier sells for the copies merged into it plus 10%, so merging never loses value.
	price := float64(relicCommonSellPrice)
	relicTiers[0].SellPrice = relicCommonSellPrice
	for tier := 1; tier < len(relicTiers); tier++ {
		price = math.Round(price * float64(relicTiers[tier].MergeCost) * 1.1)
		relicTiers[tier].SellPrice = int(price)
	}
}

func relicByID(id string) (relicDefinition, bool) {
	for _, relic := range relicCatalog {
		if relic.ID == id {
			return relic, true
		}
	}
	return relicDefinition{}, false
}

func validRelicStack(id string, tier int) error {
	if _, ok := relicByID(id); !ok {
		return errUnknownRelic
	}
	if tier < 0 || tier > relicMaxTier {
		return errInvalidTier
	}
	return nil
}

func relicCatalogState() relicCatalogView {
	return relicCatalogView{Relics: relicCatalog, Tiers: relicTiers}
}

func maxPlausibleRelicChests(survivalSeconds int) int {
	if survivalSeconds <= 0 {
		return 0
	}
	return (survivalSeconds + relicChestSlackSeconds) / relicChestMinSeconds
}

// rollRelic picks a relic uniformly from the catalog and a tier by drop weight.
// Tiers without a drop weight are only reachable by merging.
func rollRelic() relicDrop {
	relic := relicCatalog[rand.IntN(len(relicCatalog))]
	total := 0
	for _, tier := range relicTiers {
		total += tier.DropWeight
	}
	roll := rand.IntN(total)
	for index, tier := range relicTiers {
		if roll < tier.DropWeight {
			return relicDrop{Relic: relic.ID, Tier: index}
		}
		roll -= tier.DropWeight
	}
	return relicDrop{Relic: relic.ID, Tier: 0}
}

type sqlRunner interface {
	Exec(query string, args ...any) (sql.Result, error)
	Query(query string, args ...any) (*sql.Rows, error)
	QueryRow(query string, args ...any) *sql.Row
}

func ensureRelicSchema(db *sql.DB) error {
	_, err := db.Exec(`
		CREATE TABLE IF NOT EXISTS game_relics (
			user_id INTEGER NOT NULL,
			relic_id TEXT NOT NULL,
			tier INTEGER NOT NULL,
			count INTEGER NOT NULL DEFAULT 0,
			updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
			PRIMARY KEY (user_id, relic_id, tier),
			FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE
		);

		CREATE TABLE IF NOT EXISTS game_relic_trades (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			message_id INTEGER NOT NULL UNIQUE,
			seller_user_id INTEGER NOT NULL,
			seller_username TEXT NOT NULL,
			target_user_id INTEGER,
			target_username TEXT,
			offer_relic_id TEXT NOT NULL,
			offer_tier INTEGER NOT NULL,
			offer_count INTEGER NOT NULL CHECK (offer_count > 0),
			want_relic_id TEXT,
			want_tier INTEGER,
			want_count INTEGER NOT NULL DEFAULT 0,
			want_gold INTEGER NOT NULL DEFAULT 0,
			status TEXT NOT NULL DEFAULT 'open' CHECK (status IN ('open', 'accepted', 'cancelled', 'expired')),
			resolved_by_user_id INTEGER,
			resolved_by_username TEXT,
			resolve_message_id INTEGER,
			created_at DATETIME NOT NULL,
			FOREIGN KEY (seller_user_id) REFERENCES users(id) ON DELETE CASCADE
		);

		CREATE INDEX IF NOT EXISTS idx_game_relic_trades_status ON game_relic_trades(status, created_at);
		CREATE INDEX IF NOT EXISTS idx_game_relic_trades_resolve ON game_relic_trades(resolve_message_id);
	`)
	return err
}

// relicInventory returns the user's non-empty stacks for relics still in the catalog.
func relicInventory(q sqlRunner, userID int64) ([]relicStack, error) {
	rows, err := q.Query(`
		SELECT relic_id, tier, count
		FROM game_relics
		WHERE user_id = ? AND count > 0
		ORDER BY relic_id ASC, tier DESC
	`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	stacks := make([]relicStack, 0)
	for rows.Next() {
		var stack relicStack
		if err := rows.Scan(&stack.Relic, &stack.Tier, &stack.Count); err != nil {
			return nil, err
		}
		if validRelicStack(stack.Relic, stack.Tier) != nil {
			continue
		}
		stacks = append(stacks, stack)
	}
	return stacks, rows.Err()
}

// relicBonuses sums, per stat, the value of the best tier owned of each relic.
// Duplicates only matter as merge material.
func relicBonuses(stacks []relicStack) map[string]float64 {
	best := make(map[string]int)
	for _, stack := range stacks {
		if current, ok := best[stack.Relic]; !ok || stack.Tier > current {
			best[stack.Relic] = stack.Tier
		}
	}
	bonuses := make(map[string]float64)
	for id, tier := range best {
		relic, ok := relicByID(id)
		if !ok {
			continue
		}
		bonuses[relic.Stat] += relic.Values[tier]
		if relic.Stat2 != "" {
			bonuses[relic.Stat2] += relic.Values2[tier]
		}
	}
	return bonuses
}

func addRelic(q sqlRunner, userID int64, id string, tier, count int) error {
	_, err := q.Exec(`
		INSERT INTO game_relics (user_id, relic_id, tier, count, updated_at)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(user_id, relic_id, tier) DO UPDATE SET
			count = game_relics.count + excluded.count,
			updated_at = excluded.updated_at
	`, userID, id, tier, count, time.Now().UTC().Format(time.RFC3339))
	return err
}

// takeRelic removes count copies, failing with errNotEnoughRelics (and changing
// nothing) when the stack is too small. The guard in the WHERE clause keeps
// concurrent requests from overspending a stack.
func takeRelic(q sqlRunner, userID int64, id string, tier, count int) error {
	result, err := q.Exec(`
		UPDATE game_relics
		SET count = count - ?, updated_at = ?
		WHERE user_id = ? AND relic_id = ? AND tier = ? AND count >= ?
	`, count, time.Now().UTC().Format(time.RFC3339), userID, id, tier, count)
	if err != nil {
		return err
	}
	updated, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if updated != 1 {
		return errNotEnoughRelics
	}
	_, err = q.Exec(`DELETE FROM game_relics WHERE user_id = ? AND relic_id = ? AND tier = ? AND count <= 0`, userID, id, tier)
	return err
}

func (s *JayliveService) relicState(q sqlRunner, userID int64) (map[string]any, error) {
	stacks, err := relicInventory(q, userID)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"relics":       stacks,
		"relicBonuses": relicBonuses(stacks),
		"relicCatalog": relicCatalogState(),
	}, nil
}

// MergeRelics turns MergeCost copies of one tier into one copy of the next tier.
func (s *JayliveService) MergeRelics(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	user, ok := auth.UserFromContext(r.Context())
	if !ok {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	var payload struct {
		Relic string `json:"relic"`
		Tier  int    `json:"tier"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&payload); err != nil {
		http.Error(w, "Bad Request", http.StatusBadRequest)
		return
	}
	payload.Relic = strings.TrimSpace(payload.Relic)
	if err := validRelicStack(payload.Relic, payload.Tier); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if payload.Tier >= relicMaxTier {
		http.Error(w, "Exotic relics cannot be merged further.", http.StatusBadRequest)
		return
	}

	if err := s.mergeRelic(user.ID, payload.Relic, payload.Tier); err != nil {
		if errors.Is(err, errNotEnoughRelics) {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	response, err := s.relicState(s.db, user.ID)
	if err != nil {
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}
	writeGameJSON(w, response)
}

func (s *JayliveService) mergeRelic(userID int64, id string, tier int) error {
	if err := validRelicStack(id, tier); err != nil {
		return err
	}
	if tier >= relicMaxTier {
		return errInvalidTier
	}
	cost := relicTiers[tier+1].MergeCost
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := takeRelic(tx, userID, id, tier, cost); err != nil {
		return err
	}
	if err := addRelic(tx, userID, id, tier+1, 1); err != nil {
		return err
	}
	return tx.Commit()
}

// SellRelics trades relics back for Jaylive gold at the tier's sell price.
func (s *JayliveService) SellRelics(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	user, ok := auth.UserFromContext(r.Context())
	if !ok {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	var payload struct {
		Relic string `json:"relic"`
		Tier  int    `json:"tier"`
		Count int    `json:"count"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&payload); err != nil {
		http.Error(w, "Bad Request", http.StatusBadRequest)
		return
	}
	payload.Relic = strings.TrimSpace(payload.Relic)
	if err := validRelicStack(payload.Relic, payload.Tier); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if payload.Count < 1 || payload.Count > relicMaxStackChange {
		http.Error(w, "Sell between 1 and 1000 relics at a time.", http.StatusBadRequest)
		return
	}

	if _, err := s.sellRelic(user, payload.Relic, payload.Tier, payload.Count); err != nil {
		if errors.Is(err, errNotEnoughRelics) {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	response, err := s.relicState(s.db, user.ID)
	if err != nil {
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}
	profile, err := s.profile(r)
	if err != nil {
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}
	response["profile"] = profile
	response["shop"] = shopState(profile)
	writeGameJSON(w, response)
}

func (s *JayliveService) sellRelic(user auth.User, id string, tier, count int) (int, error) {
	gold := relicTiers[tier].SellPrice * count
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	if err := ensureJayliveProfile(tx, user); err != nil {
		return 0, err
	}
	if err := takeRelic(tx, user.ID, id, tier, count); err != nil {
		return 0, err
	}
	if _, err := tx.Exec(`UPDATE game_profiles SET gold = gold + ? WHERE user_id = ?`, gold, user.ID); err != nil {
		return 0, err
	}
	return gold, tx.Commit()
}
