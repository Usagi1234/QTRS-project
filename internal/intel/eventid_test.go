package intel

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestEventIDVectors(t *testing.T) {
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(root, "fixtures", "news", "event_id_test_vectors.json"))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Vectors []struct {
			Name          string `json:"name"`
			CanonicalJSON string `json:"canonical_json"`
			EventID       string `json:"event_id"`
			Input         struct {
				Asset             string `json:"asset"`
				SourceKey         string `json:"source_key"`
				URLOrEmpty        string `json:"url_or_empty"`
				PublishedAtOrDay  string `json:"published_at_or_day"`
				TitleNormalized   string `json:"title_normalized"`
			} `json:"input"`
		} `json:"vectors"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	for _, v := range doc.Vectors {
		got := ComputeEventID(v.Input.Asset, v.Input.SourceKey, v.Input.URLOrEmpty, v.Input.PublishedAtOrDay, v.Input.TitleNormalized)
		if got != v.EventID {
			t.Fatalf("%s: got %s want %s", v.Name, got, v.EventID)
		}
	}
}
