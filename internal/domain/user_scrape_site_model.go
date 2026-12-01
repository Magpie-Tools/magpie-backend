package domain

import "time"

const (
	ScrapeFetchHTTP    = "http"
	ScrapeFetchBrowser = "browser"

	// ScrapeSourceManagedBySearXNG marks a subscription the SearXNG plugin
	// created. The plugin may prune it, and the scraper fetches it and ingests
	// its proxies under the strict public-only egress policy.
	ScrapeSourceManagedBySearXNG = "searxng"
)

func ValidScrapeFetchMode(mode string) bool {
	return mode == ScrapeFetchHTTP || mode == ScrapeFetchBrowser
}

type WorkspaceScrapeSite struct {
	// The schema default preserves browser rendering for existing associations.
	// New source imports explicitly select HTTP unless requested otherwise.
	FetchMode string `gorm:"not null;default:browser"`
	// ManagedBy names the plugin that created this subscription. It is empty
	// for subscriptions a workspace added itself.
	ManagedBy            string `gorm:"size:32;not null;default:''"`
	LastScrapedAt        *time.Time
	LastScrapeStatus     string    `gorm:"not null;default:''"`
	LastScrapeError      string    `gorm:"not null;default:''"`
	LastScrapeProxyCount int       `gorm:"not null;default:0"`
	WorkspaceID          uint      `gorm:"column:workspace_id;primaryKey"`
	ScrapeSiteID         uint64    `gorm:"primaryKey"`
	CreatedAt            time.Time `gorm:"autoCreateTime"`
}

func (WorkspaceScrapeSite) TableName() string {
	return "user_scrape_site"
}

// UserScrapeSite is the compatibility name for a workspace's source subscription.
//
// Deprecated: Use WorkspaceScrapeSite.
type UserScrapeSite = WorkspaceScrapeSite
