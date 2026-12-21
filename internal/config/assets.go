package config

import (
	"fmt"
	"os"
	"strings"

	"gopkg.in/yaml.v3"

	"qtrs/internal/market"
)

// AssetRegistry is the authoritative enabled-symbol source.
type AssetRegistry struct {
	RegistryVersion string       `yaml:"registry_version"`
	ExchangeDefault string       `yaml:"exchange_default"`
	Assets          []AssetEntry `yaml:"assets"`
	Path            string       `yaml:"-"`
	enabled         map[string]AssetEntry
	aliasToSymbol   map[string]string
}

// AssetEntry describes one market symbol.
type AssetEntry struct {
	Symbol  string   `yaml:"symbol"`
	Enabled bool     `yaml:"enabled"`
	Base    string   `yaml:"base"`
	Quote   string   `yaml:"quote"`
	Market  string   `yaml:"market"`
	Aliases []string `yaml:"aliases"`
}

// LoadAssetRegistry reads configs/assets.yaml (or override path).
func LoadAssetRegistry(path string) (*AssetRegistry, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var reg AssetRegistry
	if err := yaml.Unmarshal(raw, &reg); err != nil {
		return nil, fmt.Errorf("parse assets config %q: invalid YAML", path)
	}
	reg.Path = path
	reg.enabled = map[string]AssetEntry{}
	reg.aliasToSymbol = map[string]string{}
	enabledCount := 0
	for _, a := range reg.Assets {
		sym := strings.TrimSpace(a.Symbol)
		if sym == "" {
			return nil, fmt.Errorf("assets registry entry missing symbol")
		}
		if a.Enabled {
			reg.enabled[sym] = a
			enabledCount++
		}
		reg.aliasToSymbol[strings.ToUpper(sym)] = sym
		for _, alias := range a.Aliases {
			reg.aliasToSymbol[strings.ToUpper(strings.TrimSpace(alias))] = sym
		}
	}
	if enabledCount == 0 {
		return nil, fmt.Errorf("assets registry must enable at least one symbol")
	}
	return &reg, nil
}

// ValidateAgainstMarket ensures research.yaml does not compete with the registry.
func (r *AssetRegistry) ValidateAgainstMarket(marketSymbol string) error {
	if r == nil {
		return fmt.Errorf("assets registry is required")
	}
	sym := strings.TrimSpace(marketSymbol)
	if sym == "" {
		return fmt.Errorf("market.symbol is required")
	}
	entry, ok := r.enabled[sym]
	if !ok || !entry.Enabled {
		return fmt.Errorf("market.symbol %q must be an enabled registry asset", sym)
	}
	active := market.ActiveSymbol()
	if len(r.enabled) != 1 || sym != active {
		// Sole-active-asset scope: the active asset alone is enabled.
		if _, ok := r.enabled[active]; !ok || len(r.enabled) != 1 {
			return fmt.Errorf("the active asset %s must be the sole enabled research asset", active)
		}
	}
	return nil
}

// IsEnabledSymbol reports whether symbol is the enabled research asset.
func (r *AssetRegistry) IsEnabledSymbol(symbol string) bool {
	if r == nil {
		return false
	}
	_, ok := r.enabled[strings.TrimSpace(symbol)]
	return ok
}

// AllowsRelatedAsset permits related ticker metadata on an item.
// Disabled research symbols may still appear as related metadata (for example ETH)
// without enabling them as report.asset. Empty tokens are rejected.
func (r *AssetRegistry) AllowsRelatedAsset(token string) bool {
	if r == nil {
		return false
	}
	tok := strings.ToUpper(strings.TrimSpace(token))
	return tok != ""
}

// EnabledSymbols returns enabled symbols in registry order.
func (r *AssetRegistry) EnabledSymbols() []string {
	if r == nil {
		return nil
	}
	out := make([]string, 0, len(r.enabled))
	for _, a := range r.Assets {
		if a.Enabled {
			out = append(out, a.Symbol)
		}
	}
	return out
}
