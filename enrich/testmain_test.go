package enrich

import (
	"os"
	"testing"

	"github.com/arbaz-wft/anvil/db"
)

func TestMain(m *testing.M) {
	db.SuffixTestDatabase("enrich")
	os.Exit(m.Run())
}
