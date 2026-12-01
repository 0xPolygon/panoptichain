package observer

import (
	"context"
	"os"
	"testing"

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

	m := NewMessage(testNetwork, "test", uint64(1234))
	o.Notify(context.Background(), m)

	name := testNetwork.GetName()
	if got, ok := gaugeValue(t, o.finalizedHeight, name, "test"); !ok || got != 1234 {
		t.Fatalf("finalized_height = %v (set %v), want 1234", got, ok)
	}
	if got, ok := gaugeValue(t, o.lastRead, name, "test"); !ok || got != float64(m.Time().Unix()) {
		t.Fatalf("finalized_height_read_timestamp_seconds = %v (set %v), want %d", got, ok, m.Time().Unix())
	}
}
