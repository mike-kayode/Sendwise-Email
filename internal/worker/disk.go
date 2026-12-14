package worker

import (
	"syscall"
)

func (w *Worker) warnIfDiskSpaceLow() {
	var stats syscall.Statfs_t
	if err := syscall.Statfs("/", &stats); err != nil {
		w.logger.Warn("check root filesystem capacity", "error", err)
		return
	}
	freePercent := diskFreePercent(stats.Blocks, stats.Bavail)
	freeInodePercent := inodeFreePercent(stats.Files, stats.Ffree)
	if shouldWarnLowDiskSpace(freePercent, freeInodePercent) {
		w.logger.Warn("root filesystem free space is low",
			"free_percent", freePercent,
			"available_bytes", uint64(stats.Bavail)*uint64(stats.Bsize),
			"free_inode_percent", freeInodePercent,
		)
	}
}

func shouldWarnLowDiskSpace(freePercent, freeInodePercent float64) bool {
	return freePercent < 12 || freeInodePercent < 20
}

func diskFreePercent(totalBlocks, availableBlocks uint64) float64 {
	if totalBlocks == 0 {
		return 0
	}
	return float64(availableBlocks) * 100 / float64(totalBlocks)
}

func inodeFreePercent(totalInodes, availableInodes uint64) float64 {
	if totalInodes == 0 {
		return 0
	}
	return float64(availableInodes) * 100 / float64(totalInodes)
}
