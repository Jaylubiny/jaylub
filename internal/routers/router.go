package router

import (
	"jaylub/internal/auth"
	"jaylub/internal/email"
	"jaylub/internal/handlers/root"
	"jaylub/internal/typing"
	"net/http"
)

type route struct {
	pattern string
	handler http.HandlerFunc
}

// Router for main site (:8080)
func Basic(authService *auth.Service) (http.Handler, error) {
	handlers.UseStatsDB(authService.DB())
	chatService := handlers.NewChatService(authService.DB())
	jayliveService, err := handlers.NewJayliveService(authService.DB())
	if err != nil {
		return nil, err
	}
	typingService, err := typing.NewService(authService.DB())
	if err != nil {
		return nil, err
	}

	routes := []route{
		{"/", handlers.Home},
		{"/typing", typingService.Page},
		{"/typing/settings", typingService.SettingsPage},
		{"/api/typing/score", typingService.Score},
		{"/api/typing/leaderboard", typingService.Leaderboard},
		{"/api/typing/user-stats", typingService.UserStats},
		{"/about", handlers.About},
		{"/me", handlers.Me},
		{"/settings", handlers.SettingsWithTyping(authService)},
		{"/terms", handlers.Terms(authService)},
		{"/contacts", handlers.Contacts},
		{"/docs", handlers.Docs},
		{"/documentation", handlers.Docs},
		{"/game/test", handlers.GameTest},
		{"/game/jaylive", jayliveService.Page},
		{"/game/jaylive/state", jayliveService.State},
		{"/game/jaylive/start", jayliveService.StartRun},
		{"/game/jaylive/shop", jayliveService.BuyUpgrade},
		{"/game/jaylive/character", jayliveService.Character},
		{"/game/jaylive/run", jayliveService.SubmitRun},
		{"/game/jaylive/leaderboard", jayliveService.Leaderboard},
		{"/game/jaylive/relics/merge", jayliveService.MergeRelics},
		{"/game/jaylive/relics/sell", jayliveService.SellRelics},

		{"/wiki", handlers.Wiki},
		{"/wiki/C", handlers.Wiki_C},
		{"/wiki/jaylub1", handlers.Wiki_Jaylub},
		{"/wiki/jaylub", handlers.Wiki_Jaylub1},

		{"/pages", handlers.Page},
		{"/pages/jayware", handlers.Jayware},
		{"/pages/jayware/download", handlers.JaywareDownload},
		{"/pages/jayos", handlers.Jayos},
		{"/pages/nullc", handlers.Nullc},
		{"/pages/allah", handlers.Allah},
		{"/pages/jaylub", handlers.Jaylub},
		{"/pages/services", handlers.Services},

		{"/discord", handlers.Discord},
		{"/discord/allah/callback", handlers.AllahCallback},
		{"/.well-known/discord", handlers.DiscordWellKnown},

		{"/chat", chatService.Page},
		{"/chat/gift-recipients", chatService.GiftRecipients},
		{"/chat/gift", chatService.GiftCoins},
		{"/chat/gift/claim", chatService.ClaimGiftCard},
		{"/chat/relics", chatService.RelicInventory},
		{"/chat/relic-trade", chatService.CreateRelicTrade},
		{"/chat/relic-trade/accept", chatService.AcceptRelicTrade},
		{"/chat/relic-trade/cancel", chatService.CancelRelicTrade},
		{"/chat/messages", chatService.Messages},
		{"/chat/send", chatService.SendMessage},
		{"/chat/files/", chatService.File},
	}
	return newMux(routes, authService, mainSite), nil
}

// Dedicated Router for email.jaylub.com (:9010)
func Email(emailService *email.Service, authService *auth.Service) http.Handler {
	handlers.UseStatsDB(authService.DB())
	emailHandler := handlers.NewEmailHandler(emailService)

	routes := []route{
		{"/{$}", handlers.EmailPage(authService.DB())},
		{"/about", handlers.About},
		{"/me", handlers.Me},
		{"/settings", handlers.Settings(authService)},
		{"/terms", handlers.Terms(authService)},
		{"/contacts", handlers.Contacts},
		{"/docs", handlers.Docs},
		{"/documentation", handlers.Docs},
		{"/api/emails", emailHandler.GetEmails},
		{"/api/emails/attachments/", emailHandler.DownloadAttachment},
		{"/api/emails/html", emailHandler.EmailHTML},
		{"/api/send", emailHandler.SendEmail},
		{"/api/emails/read", emailHandler.MarkRead},
		{"/api/emails/trash", emailHandler.MoveToTrash},
		{"/api/emails/restore", emailHandler.Restore},
		{"/api/emails/delete", emailHandler.DeleteFromTrash},
	}
	publicMux := http.NewServeMux()
	publicMux.HandleFunc("/api/webhooks/incoming", emailHandler.HandleWebhook)
	publicMux.Handle("/", newMux(routes, authService, emailSite))
	return publicMux
}

func newMux(routes []route, authService *auth.Service, site auth.PublicSite) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/login", authService.LoginPage())
	mux.HandleFunc("/logout", authService.LogoutHandler())
	for _, route := range routes {
		mux.HandleFunc(route.pattern, route.handler)
	}
	mountStaticFiles(mux)
	mountSEO(mux, site)
	return authService.MiddlewareWithPreviews(mux, site)
}

func mountStaticFiles(mux *http.ServeMux) {
	fs := http.FileServer(http.Dir("./web/static"))
	mux.Handle("/web/static/", http.StripPrefix("/web/static/", fs))
	mux.Handle("/static/", http.StripPrefix("/static/", fs))
}
