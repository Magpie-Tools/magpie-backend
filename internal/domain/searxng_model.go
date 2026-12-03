package domain

import "time"

const (
	SearXNGSourceStatusActive   = "active"
	SearXNGSourceStatusPruned   = "pruned"
	SearXNGSourceStatusRejected = "rejected"
)

// SearXNGState stores the singleton operational status and scheduling cursor
// for the SearXNG auto-discovery plugin so pacing survives restarts and leader
// failovers.
type SearXNGState struct {
	ID                  uint       `gorm:"primaryKey" json:"-"`
	LastRunAt           *time.Time `json:"last_run_at"`
	NextRunAt           *time.Time `json:"next_run_at"`
	LastStatus          string     `gorm:"size:32;not null;default:''" json:"last_status"`
	LastError           string     `gorm:"size:512;not null;default:''" json:"last_error"`
	LastQueriesRun      int        `gorm:"not null;default:0" json:"last_queries_run"`
	LastCandidatesFound int        `gorm:"not null;default:0" json:"last_candidates_found"`
	LastSourcesAdded    int        `gorm:"not null;default:0" json:"last_sources_added"`
	LastSourcesPruned   int        `gorm:"not null;default:0" json:"last_sources_pruned"`
	TotalSourcesAdded   uint64     `gorm:"not null;default:0" json:"total_sources_added"`
	TotalSourcesPruned  uint64     `gorm:"not null;default:0" json:"total_sources_pruned"`
	UpdatedAt           time.Time  `gorm:"autoUpdateTime" json:"updated_at"`
}

func (SearXNGState) TableName() string { return "searxng_states" }

// SearXNGDiscoveredSource records provenance, scrape-failure streaks, and
// re-discovery cooldowns for URLs evaluated or automatically subscribed by the
// SearXNG plugin. Rejected candidates (failed pre-subscription probe or
// unexpandable repositories) store cooldowns with Status="rejected" and
// ScrapeSiteID=nil. Manually added workspace scrape sources have no row here
// and are never pruned by the plugin.
type SearXNGDiscoveredSource struct {
	ID                      uint64     `gorm:"primaryKey;autoIncrement" json:"id"`
	WorkspaceID             uint       `gorm:"not null;uniqueIndex:idx_searxng_discovered_ws_url,priority:1;index:idx_searxng_discovered_ws_status,priority:1" json:"workspace_id"`
	URL                     string     `gorm:"type:text;not null;uniqueIndex:idx_searxng_discovered_ws_url,priority:2" json:"url"`
	ScrapeSiteID            *uint64    `gorm:"index" json:"scrape_site_id"`
	Query                   string     `gorm:"size:256;not null;default:''" json:"query"`
	Status                  string     `gorm:"size:24;not null;default:'active';index:idx_searxng_discovered_ws_status,priority:2" json:"status"`
	PruneReason             string     `gorm:"size:128;not null;default:''" json:"prune_reason"`
	ConsecutiveEmptyScrapes uint32     `gorm:"not null;default:0" json:"consecutive_empty_scrapes"`
	LastObservedScrapeAt    *time.Time `json:"last_observed_scrape_at"`
	FirstDiscoveredAt       time.Time  `gorm:"not null" json:"first_discovered_at"`
	LastSeenAt              time.Time  `gorm:"not null" json:"last_seen_at"`
	CooldownUntil           *time.Time `gorm:"index" json:"cooldown_until"`
	CreatedAt               time.Time  `gorm:"autoCreateTime" json:"created_at"`
	UpdatedAt               time.Time  `gorm:"autoUpdateTime" json:"updated_at"`
}

func (SearXNGDiscoveredSource) TableName() string { return "searxng_discovered_sources" }
