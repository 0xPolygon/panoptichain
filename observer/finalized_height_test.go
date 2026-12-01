package observer

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/0xPolygon/panoptichain/config"
)

// The read timestamp is what tells a stale finalized height from a stalled
// chain, so it must follow every published read and come from the message.
func TestFinalizedHeightObserver_RecordsReadTime(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(dir+"/config.yml", []byte("namespace: test\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	if err := config.Init(); err != nil {
		t.Fatalf("config.Init: %v", err)
	}

	o := new(FinalizedHeightObserver)
	o.Register(NewEventBus())

	// The read happens early in the cycle and the message goes out at its end:
	// the gauge must carry the read time, not the publish time.
	readAt := time.Now().Add(-90 * time.Second)
	o.Notify(context.Background(), NewMessage(testNetwork, "test", &FinalizedHeight{Height: 1234, ReadAt: readAt}))

	name := testNetwork.GetName()
	if got, ok := gaugeValue(t, o.finalizedHeight, name, "test"); !ok || got != 1234 {
		t.Fatalf("finalized_height = %v (set %v), want 1234", got, ok)
	}
	if got, ok := gaugeValue(t, o.lastRead, name, "test"); !ok || got != float64(readAt.Unix()) {
		t.Fatalf("finalized_height_read_timestamp_seconds = %v (set %v), want the read time %d", got, ok, readAt.Unix())
	}
}

// A provider whose read never succeeds must still have a series, starting at
// process start, so it reads as stale rather than as no data.
func TestFinalizedHeightObserver_StartsConfiguredProviders(t *testing.T) {
	dir := t.TempDir()
	body := `
namespace: test_start
providers:
  rpc:
    - name: "Polygon Amoy"
      label: "tenderly.co"
      url: "http://127.0.0.1:1"
`
	if err := os.WriteFile(dir+"/config.yml", []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	if err := config.Init(); err != nil {
		t.Fatalf("config.Init: %v", err)
	}

	before := time.Now().Unix()
	o := new(FinalizedHeightObserver)
	o.Register(NewEventBus())

	// Count before reading: looking a series up by label creates it. The
	// namespace is this test's own, as metrics register in a shared registry.
	if n := seriesCount(o.finalizedHeight); n != 0 {
		t.Fatalf("finalized_height has %d series before any read, want none", n)
	}
	if n := seriesCount(o.lastRead); n != 1 {
		t.Fatalf("read timestamp has %d series, want one per configured provider", n)
	}

	got, _ := gaugeValue(t, o.lastRead, "Polygon Amoy", "tenderly.co")
	if got < float64(before) || got > float64(time.Now().Unix()) {
		t.Fatalf("read timestamp = %v, want process start", got)
	}
}

func seriesCount(c prometheus.Collector) int {
	ch := make(chan prometheus.Metric, 64)
	c.Collect(ch)
	close(ch)
	return len(ch)
}
