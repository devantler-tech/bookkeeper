package posting

import (
	"bytes"
	"context"
	"io"
	"os/exec"
	"time"
)

// ReceiptPDFWorkerArg identifies the private stdin-to-stdout PDF worker command.
const ReceiptPDFWorkerArg = "_read-receipt-pdf"

const pdfWorkerPipeTimeout = 100 * time.Millisecond

// RunReceiptPDFWorker extracts bounded receipt text over private process pipes.
func RunReceiptPDFWorker(input io.Reader, output io.Writer) int {
	data, valid := readReceiptPDFBytes(input)
	if !valid {
		return 1
	}

	text, ok := extractReceiptText(context.Background(), data)
	if !ok {
		return 1
	}

	_, err := io.WriteString(output, text)
	if err != nil {
		return 1
	}

	return 0
}

func readReceiptPDFBytes(input io.Reader) ([]byte, bool) {
	data, err := io.ReadAll(io.LimitReader(input, maxReceiptBytes+1))

	return data, err == nil && len(data) > 0 && len(data) <= maxReceiptBytes
}

func readPDFInWorker(ctx context.Context, executable string, data []byte) (string, bool) {
	// CommandContext stops parser work that cannot observe cancellation within the PDF library.
	command := exec.CommandContext(ctx, executable, ReceiptPDFWorkerArg)
	command.Stdin = bytes.NewReader(data)
	command.Env = []string{"GOMAXPROCS=1", "GOMEMLIMIT=24MiB"}
	command.WaitDelay = pdfWorkerPipeTimeout

	output, err := command.Output()
	if err != nil {
		return "", false
	}

	return string(output), len(output) <= maxReceiptText
}
