package ingestion

import (
	"testing"

	"github.com/Rahmannugar/macro-terminal/server/internal/sources/models"
)

func TestPressureSlowsArticleSourcesOnly(t *testing.T) {
	r := Runner{cadences: DefaultCadences()}
	for kind, factor := range map[string]int{"news": 2, "official": 2, "calendar": 1, "candles": 1} {
		s := models.SourceConfigurationWithSource{SourceType: kind}
		normal := r.cadence(s)
		r.SetArticlePressure(true)
		if int(r.cadence(s)/normal) != factor {
			t.Fatal(kind)
		}
		r.SetArticlePressure(false)
		if r.cadence(s) != normal {
			t.Fatal(kind)
		}
	}
}
