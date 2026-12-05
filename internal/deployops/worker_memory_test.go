package deployops

import (
	"os"
	"strings"
	"testing"
	"testing/fstest"
)

func TestWorkerMemoryLimitAfterBallooning(t *testing.T) {
	const group = "sys/fs/cgroup/" + workerSlice + "/"
	pageSize := uint64(os.Getpagesize())
	wantLimit := uint64(8500549632) / pageSize * pageSize
	for _, test := range []struct {
		name, currentLimit, usage string
		want                      uint64
		err                       string
	}{
		{"stale percentage limit", "12202610688", "147288064", wantLimit, ""},
		{"reserve is too small", "11200000000", "147288064", wantLimit, ""},
		{"keep a valid custom limit", "10000000000", "147288064", 0, ""},
		{"keep an unlimited setting", "max", "", 0, ""},
		{"avoid shrinking below active memory", "12202610688", "9000000000", 0, "cannot lower"},
	} {
		t.Run(test.name, func(t *testing.T) {
			host := fstest.MapFS{
				"proc/meminfo":           {Data: []byte("MemTotal: 11068424 kB\n")},
				group + "memory.max":     {Data: []byte(test.currentLimit + "\n")},
				group + "memory.current": {Data: []byte(test.usage + "\n")},
			}
			got, err := workerMemoryLimit(host)
			if test.err != "" {
				if err == nil || !strings.Contains(err.Error(), test.err) {
					t.Fatalf("want error containing %q, got %v", test.err, err)
				}
				return
			}
			if err != nil || got != test.want {
				t.Fatalf("got %d, %v, want %d", got, err, test.want)
			}
		})
	}
}
