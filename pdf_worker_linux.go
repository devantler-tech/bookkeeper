package main

import "syscall"

const receiptPDFWorkerDataLimit = 80 << 20

func limitReceiptPDFWorkerMemory() bool {
	var limit syscall.Rlimit

	err := syscall.Getrlimit(syscall.RLIMIT_DATA, &limit)
	if err != nil {
		return false
	}

	// Linux counts the Go runtime's reserved writable virtual memory toward this limit.
	// Keep enough headroom for the runtime while bounding growth during PDF extraction.
	limit.Cur = min(limit.Cur, receiptPDFWorkerDataLimit)
	limit.Max = limit.Cur

	return syscall.Setrlimit(syscall.RLIMIT_DATA, &limit) == nil
}
