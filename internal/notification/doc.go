// Package notification delivers research alerts via a durable Postgres outbox (Phase 3).
// Discord webhook secrets must come from environment variables only.
// Dispatch remains disabled until explicitly enabled by configuration.
package notification
