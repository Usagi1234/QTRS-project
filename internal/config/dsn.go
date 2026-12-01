package config

import (
	"strings"

	"qtrs/internal/testdb"
)

// DBTarget is a parsed PostgreSQL connection identity used for isolation checks.
type DBTarget struct {
	Host     string
	Port     string
	Database string
	User     string
	Raw      string
}

// ParseDBTarget parses a PostgreSQL URL or keyword DSN into a normalized target.
func ParseDBTarget(dsn string) (DBTarget, error) {
	t, err := testdb.ParseDSNTarget(dsn)
	if err != nil {
		return DBTarget{}, err
	}
	return DBTarget{
		Host:     t.Host,
		Port:     t.Port,
		Database: t.Database,
		User:     t.User,
		Raw:      dsn,
	}, nil
}

// SameDatabase reports whether two targets refer to the same database name
// (case-insensitive), regardless of DSN spelling differences.
func (t DBTarget) SameDatabase(other DBTarget) bool {
	return strings.EqualFold(t.Database, other.Database)
}

// SameTarget reports host+port+database equality after normalization.
func (t DBTarget) SameTarget(other DBTarget) bool {
	return t.SameDatabase(other) && t.Host == other.Host && t.Port == other.Port
}
