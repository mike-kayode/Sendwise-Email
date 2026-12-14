package worker

import "testing"

func TestDiskFreePercent(t *testing.T) {
	tests := []struct {
		name      string
		total     uint64
		available uint64
		want      float64
	}{
		{name: "healthy capacity", total: 100, available: 15, want: 15},
		{name: "low capacity threshold", total: 100, available: 11, want: 11},
		{name: "unknown total capacity", total: 0, available: 10, want: 0},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := diskFreePercent(test.total, test.available); got != test.want {
				t.Fatalf("diskFreePercent() = %v, want %v", got, test.want)
			}
		})
	}
}

func TestInodeFreePercent(t *testing.T) {
	tests := []struct {
		total, available uint64
		want             float64
	}{
		{total: 100, available: 20, want: 20},
		{total: 100, available: 19, want: 19},
		{total: 0, available: 10, want: 0},
	}
	for _, test := range tests {
		if got := inodeFreePercent(test.total, test.available); got != test.want {
			t.Errorf("inodeFreePercent(%d, %d) = %v, want %v",
				test.total, test.available, got, test.want)
		}
	}
}

func TestShouldWarnLowDiskSpaceIncludesInodeThreshold(t *testing.T) {
	if !shouldWarnLowDiskSpace(50, 19.99) {
		t.Fatal("19.99% free inodes should warn")
	}
	if shouldWarnLowDiskSpace(50, 20) {
		t.Fatal("20% free inodes and healthy disk space should not warn")
	}
	if !shouldWarnLowDiskSpace(11.99, 50) {
		t.Fatal("11.99% free disk space should warn")
	}
}
