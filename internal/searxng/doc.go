// Package searxng implements the opt-in, instance-admin SearXNG proxy-source
// auto-discovery plugin. It queries an admin-configured SearXNG JSON API,
// expands GitHub/GitLab repositories, folders, and multi-file Gists into raw
// proxy-list endpoints, normalizes and filters candidate URLs against Maglane's
// strict public outbound guard and website blacklist, probes candidates before
// subscription to verify they contain valid public proxies, subscribes passing
// sources in HTTP fetch mode to a verified admin-only workspace, tracks
// provenance and cooldowns in PostgreSQL, and prunes dead or empty
// auto-discovered sources. When disabled, its background routine remains parked
// on configuration changes with zero Redis, database, or network activity.
package searxng
