package router

import (
	"fmt"
	"jaylub/internal/auth"
	"net/http"
	"sort"
	"strings"
)

// Metadata that logged-out visitors and search engines see for members-only
// pages. Keep descriptions true to what the page offers once signed in.
var mainSite = auth.PublicSite{
	BaseURL: "https://jaylub.com",
	Previews: map[string]auth.PagePreview{
		"/":               preview("Jaylubiny", "Jaylubiny focuses on optimizing workflows and automating tasks. The site offers email, community chat, games, a typing test, documentation and project tools. Jaylub, a fictional stinky character, is the mascot."),
		"/about":          preview("About Jaylub", "About Jaylub and the Jaylubiny project: the wiki hub, the Jaylub character and the ecosystem around the website."),
		"/me":             preview("preclik02 - About me", "About preclik02, the developer behind Jaylub: interests, projects and public GitHub activity."),
		"/contacts":       preview("Contact Jaylub", "How to contact the Jaylub team: support email and community channels."),
		"/docs":           preview("Jaylub documentation", "Project documentation for the Jaylub website: how the site works and where to find the source code."),
		"/documentation":  preview("Jaylub documentation", "Project documentation for the Jaylub website: how the site works and where to find the source code."),
		"/typing":         preview("WPM typing test", "Practice your typing speed, track your personal best words per minute and compare scores on the community leaderboard."),
		"/game/jaylive":   preview("Jaylive - 2D arena survival game", "Jaylive is a 2D arena survival game: fight waves of enemies, collect gold, unlock characters, buy permanent upgrades, find relics in rare chests, merge them up to Exotic and trade them with other players."),
		"/game/test":      preview("Jaylub platformer", "A small Jaylub platformer game you can play in the browser."),
		"/chat":           preview("Jaylub community chat", "Global community chat room for Jaylub members, with live messages, Jaylive coin gift cards and relic trades."),
		"/wiki":           preview("Jaylub wiki", "The Jaylub wiki: the main entity, lore and core ideas behind the Jaylub world, plus technical pages like the C programming language."),
		"/wiki/C":         preview("C programming language - Jaylub wiki", "The C programming language: fast, low-level and foundational. Overview and key features of the general-purpose procedural language."),
		"/wiki/jaylub":    preview("Jaylub - Jaylub wiki", "Jaylub, a fictional guy who loves football: introduction, an average day and the household."),
		"/pages":          preview("Jaylub pages", "The core character and concept behind the Jaylub world, explorations and ideas, and the services on offer."),
		"/pages/jayware":  preview("Jayware", "Jayware: educational cybersecurity and analysis content, with a security disclaimer and rules on prohibited use."),
		"/pages/jayos":    preview("JayOS", "JayOS, a minimal CLI-first operating environment for focused development."),
		"/pages/nullc":    preview("NullC", "NullC, a C-like programming language focused on cleaner syntax and fast compilation."),
		"/pages/allah":    preview("Allah Bot - Discord bot", "Allah Bot, a Discord bot for fun, voice, music and AI chat."),
		"/pages/jaylub":   preview("Jaylub Bot - Discord bot", "Jaylub Bot, a Discord bot for music, moderation, chaos and voice commands."),
		"/pages/services": preview("Developer services - Go & C", "Go and C programming services by preclik02: who preclik02 is and the services offered."),
		"/discord":        preview("Jaylub Discord", "Jaylub on Discord: bots, API callbacks and integrations, including Jaylub Bot."),
	},
}

var companySite = auth.PublicSite{
	BaseURL: "https://company.jaylub.com",
	Previews: map[string]auth.PagePreview{
		"/":      preview("Jaylubiny", "Information about Jaylubiny, a starting company focused on optimizing workflows and automating tasks."),
		"/about": preview("About Jaylubiny", "About Jaylubiny: who we are and what the company does."),
	},
}

var emailSite = auth.PublicSite{
	BaseURL: "https://email.jaylub.com",
	Previews: map[string]auth.PagePreview{
		"/": preview("Jaylub Mail", "Jaylub Mail: a free email inbox for Jaylub members to read, send and manage email at jaylub.com."),
	},
}

// mountSEO serves robots.txt and a sitemap of the site's pages. Both are
// public (exempt from the login check in auth.Middleware).
func mountSEO(mux *http.ServeMux, site auth.PublicSite) {
	if site.BaseURL == "" {
		return
	}
	paths := make([]string, 0, len(site.Previews))
	for path := range site.Previews {
		paths = append(paths, path)
	}
	sort.Strings(paths)

	var sitemap strings.Builder
	sitemap.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n")
	sitemap.WriteString(`<urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">` + "\n")
	for _, path := range paths {
		fmt.Fprintf(&sitemap, "  <url><loc>%s%s</loc></url>\n", site.BaseURL, path)
	}
	sitemap.WriteString("</urlset>\n")
	sitemapBody := sitemap.String()
	robotsBody := "User-agent: *\nAllow: /\n\nSitemap: " + site.BaseURL + "/sitemap.xml\n"

	mux.HandleFunc("GET /robots.txt", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Cache-Control", "public, max-age=3600")
		_, _ = w.Write([]byte(robotsBody))
	})
	mux.HandleFunc("GET /sitemap.xml", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml; charset=utf-8")
		w.Header().Set("Cache-Control", "public, max-age=3600")
		_, _ = w.Write([]byte(sitemapBody))
	})
}

func preview(title, description string) auth.PagePreview {
	return auth.PagePreview{Title: title, Description: description}
}
