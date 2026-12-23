package twin

import (
	"os"
	"path/filepath"
	"testing"
)

const (
	demoGIFMax   = 1536 * 1024     // 1.5 MiB each
	demoTotalMax = 6 * 1024 * 1024 // 6 MiB in all
)

// TestDemoSizes keeps the README's demo GIFs (docs/demo/, rendered by the Demos workflow) within
// the size budget, since every one is committed.
func TestDemoSizes(t *testing.T) {
	gifs, err := filepath.Glob(atRoot(filepath.Join("docs", "demo", "*.gif")))
	if err != nil {
		t.Fatal(err)
	}
	if len(gifs) == 0 {
		t.Skip("no demo GIFs in docs/demo")
	}
	var total int64
	for _, g := range gifs {
		info, err := os.Stat(g)
		if err != nil {
			t.Fatal(err)
		}
		if info.Size() > demoGIFMax {
			t.Errorf("%s is %d bytes, over %d", g, info.Size(), demoGIFMax)
		}
		total += info.Size()
	}
	if total > demoTotalMax {
		t.Errorf("the demo GIFs total %d bytes, over %d", total, demoTotalMax)
	}
}
