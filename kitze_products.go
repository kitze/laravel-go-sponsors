package sponsors

import (
	"net/url"
	"strings"
)

// KitzeProducts returns Kitze's canonical cross-app product catalog (Tinkerer Club, Sotto,
// Zero To Shipped, Glink, Supermac, Sizzy, DMX, JustWrite, Kanso, HealthMaxx, Flavors,
// GIFs.so, pwn.watch, Passlock, Tubely, Artisto, EveryIcon) as grid-ready HouseSponsors.
// Any host domain listed in excludeDomains is omitted so a product never self-advertises.
func KitzeProducts(excludeDomains ...string) []HouseSponsor {
	excluded := make(map[string]struct{}, len(excludeDomains))
	for _, d := range excludeDomains {
		norm := normalizeDomain(d)
		if norm != "" {
			excluded[norm] = struct{}{}
		}
	}

	type def struct {
		id      string
		name    string
		tagline string
		url     string
		logoURL string
	}

	catalog := []def{
		{
			id:      "kitze-tinkerer-club",
			name:    "Tinkerer Club",
			tagline: "Private community for builders, self-hosters & AI tinkerers.",
			url:     "https://tinkerer.club",
			logoURL: "https://www.kitze.io/images/projects/tinkerer-icon.png",
		},
		{
			id:      "kitze-sotto",
			name:    "Sotto",
			tagline: "Local AI voice-to-text for macOS. One-time purchase.",
			url:     "https://sotto.to",
			logoURL: "https://www.kitze.io/images/projects/sotto-icon.png",
		},
		{
			id:      "kitze-zero-to-shipped",
			name:    "Zero To Shipped",
			tagline: "Full-stack SaaS boilerplate with auth, billing & AI already wired.",
			url:     "https://zerotoshipped.com",
			logoURL: "https://www.kitze.io/images/projects/zero-to-shipped-icon.png",
		},
		{
			id:      "kitze-glink",
			name:    "Glink",
			tagline: "Smart links, portfolio pages & project hubs for indie makers.",
			url:     "https://glink.so",
			logoURL: "https://www.kitze.io/images/projects/glink.png",
		},
		{
			id:      "kitze-supermac",
			name:    "Supermac",
			tagline: "A macOS command center for everyday workflows.",
			url:     "https://supermac.io",
			logoURL: "https://www.kitze.io/images/projects/supermac-icon.png",
		},
		{
			id:      "kitze-sizzy",
			name:    "Sizzy",
			tagline: "The browser for web developers. Preview every viewport at once.",
			url:     "https://sizzy.co",
			logoURL: "https://www.kitze.io/images/projects/sizzy-icon.png",
		},
		{
			id:      "kitze-dmx",
			name:    "DMX",
			tagline: "A focused desktop client for X without the doomscroll.",
			url:     "https://dmx.to",
			logoURL: "https://www.kitze.io/images/projects/dmx.png",
		},
		{
			id:      "kitze-justwrite",
			name:    "JustWrite",
			tagline: "Distraction-free kiosk-mode writing app until you hit your goal.",
			url:     "https://justwrite.ink",
			logoURL: "https://www.kitze.io/images/projects/justwrite.png",
		},
		{
			id:      "kitze-kanso",
			name:    "Kanso",
			tagline: "Offline-first todos, habits, routines & planner with REST + MCP.",
			url:     "https://kanso.so",
			logoURL: "https://www.kitze.io/images/projects/kanso.png",
		},
		{
			id:      "kitze-healthmaxx",
			name:    "HealthMaxx",
			tagline: "All your health data, labs, sleep & wearables in one private dashboard.",
			url:     "https://healthmaxx.app",
			logoURL: "https://www.kitze.io/images/projects/healthmaxx.png",
		},
		{
			id:      "kitze-flavors",
			name:    "Flavors",
			tagline: "Copy-pasteable design flavors & UI systems for AI agents.",
			url:     "https://flavors.design",
			logoURL: "https://www.kitze.io/images/projects/flavors.svg",
		},
		{
			id:      "kitze-gifs",
			name:    "GIFs.so",
			tagline: "Search, copy & download reaction GIFs + developer API.",
			url:     "https://gifs.so",
			logoURL: "https://www.kitze.io/images/projects/gifs.png",
		},
		{
			id:      "kitze-pwn-watch",
			name:    "pwn.watch",
			tagline: "Live security incidents: CVEs, patch status & advisories.",
			url:     "https://pwn.watch",
			logoURL: "https://www.kitze.io/images/projects/pwn-watch.svg",
		},
		{
			id:      "kitze-passlock",
			name:    "Passlock",
			tagline: "Password manager with time delays & accountability gates.",
			url:     "https://passlock.to",
			logoURL: "https://www.kitze.io/images/projects/passlock.png",
		},
		{
			id:      "kitze-tubely",
			name:    "Tubely",
			tagline: "Native Mac app for YouTube — switch channels with Cmd+1-9.",
			url:     "https://tubely.cc",
			logoURL: "https://www.kitze.io/images/projects/tubely.png",
		},
		{
			id:      "kitze-artisto",
			name:    "Artisto",
			tagline: "AI creative studio for artwork, variations & visual assets.",
			url:     "https://artisto.so",
			logoURL: "https://www.kitze.io/images/projects/artisto.png",
		},
		{
			id:      "kitze-everyicon",
			name:    "EveryIcon",
			tagline: "Draw any shape to find 69,000+ free SVG icons across 21 libraries.",
			url:     "https://everyicon.dev",
			logoURL: "https://everyicon.dev/icon-512.png",
		},
		{
			id:      "kitze-pawsome",
			name:    "Pawsome",
			tagline: "Visual search across 500+ GitHub awesome lists & 140,000+ tools.",
			url:     "https://pawsome.to",
			logoURL: "https://pawsome.to/icon-512.png",
		},
	}

	out := make([]HouseSponsor, 0, len(catalog))
	for _, p := range catalog {
		if _, skip := excluded[normalizeDomain(p.url)]; skip {
			continue
		}
		h := NewGridHouseSponsor(p.id, p.name, p.tagline, p.url)
		h.LogoURL = p.logoURL
		h.Badge = "Kitze"
		out = append(out, h)
	}
	return out
}

func normalizeDomain(raw string) string {
	trimmed := strings.TrimSpace(strings.ToLower(raw))
	if trimmed == "" {
		return ""
	}
	if strings.Contains(trimmed, "://") {
		if u, err := url.Parse(trimmed); err == nil {
			trimmed = strings.ToLower(u.Hostname())
		}
	}
	return strings.TrimPrefix(strings.TrimRight(trimmed, "/"), "www.")
}
