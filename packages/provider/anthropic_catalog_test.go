package provider

import "testing"

func TestAnthropicCatalogHaiku55(t *testing.T) {
	m, err := FindModel("anthropic", "claude-haiku-5-5")
	if err != nil {
		t.Fatal(err)
	}
	if m.ContextWindow != 1000000 || m.MaxOutput != 128000 || !m.Reasoning || !m.AdaptiveThinking {
		t.Fatalf("unexpected metadata: %+v", m)
	}
	if m.PriceInput != 1 || m.PriceOutput != 5 || m.PriceCacheRead != 0.1 || m.PriceCacheWrite != 1.25 {
		t.Fatalf("unexpected pricing: %+v", m)
	}
}

func TestDefaultModelIsSonnet55(t *testing.T) {
	if DefaultModel.Provider != "anthropic" || DefaultModel.ID != "claude-sonnet-5-5" {
		t.Fatalf("DefaultModel = %s/%s", DefaultModel.Provider, DefaultModel.ID)
	}
	found := false
	for _, m := range Catalog {
		if m.Provider == DefaultModel.Provider && m.ID == DefaultModel.ID {
			found = true
		}
	}
	if !found {
		t.Fatal("DefaultModel is not a Catalog entry")
	}
}
