// Package searxng implements the opt-in, instance-admin SearXNG proxy-source
// auto-discovery plugin. It queries an admin-configured SearXNG JSON API,
// normalizes and validates candidate scrape URLs against Magpie's outbound
// egress guard and website blacklist, subscribes them in HTTP fetch mode to a
// verified admin-only workspace, tracks provenance and cooldowns in PostgreSQL,
// and prunes dead or empty auto-discovered sources. When disabled, its
// background routine remains parked on configuration changes with zero Redis,
// database, or network activity.
package searxng
