//go:build !linux

package main

func limitReceiptPDFWorkerMemory() bool {
	return true
}
