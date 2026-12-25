package posting

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"syscall"
	"time"
)

const (
	// ReceiptPDFSocketPath is the shared path used by the chart's collector and worker.
	ReceiptPDFSocketPath = "/run/bookkeeper-pdf/worker.sock"

	// ServeReceiptPDFArg starts the socket listener inside the worker container.
	ServeReceiptPDFArg = "_serve-receipt-pdf"

	// CheckReceiptPDFArg checks that the worker container can accept requests.
	CheckReceiptPDFArg = "_check-receipt-pdf"
)

const (
	receiptSocketProbeTimeout = time.Second
	receiptSocketPermissions  = 0o600
)

var (
	errReceiptSocketPath    = errors.New("receipt socket path is unavailable")
	errReceiptSocketRunning = errors.New("receipt socket is already present")
)

// UsePDFSocket sends receipts to a worker in its own container.
func (t *ReceiptTemplate) UsePDFSocket(path string) {
	t.pdfText = func(ctx context.Context, data []byte) (string, error) {
		return readPDFFromSocket(ctx, path, data)
	}
}

// CheckReceiptPDFSocket checks the listener using an empty connection.
func CheckReceiptPDFSocket(ctx context.Context, path string) bool {
	var dialer net.Dialer

	dialer.Timeout = receiptSocketProbeTimeout

	conn, err := dialer.DialContext(ctx, "unix", path)
	if err != nil {
		return false
	}

	return conn.Close() == nil
}

// readPDFFromSocket reports a worker that cannot be reached as an error of its own. A worker that
// accepts the PDF and gives no text could not read it.
func readPDFFromSocket(ctx context.Context, path string, data []byte) (string, error) {
	var dialer net.Dialer

	conn, err := dialer.DialContext(ctx, "unix", path)
	if err != nil {
		return "", ErrReceiptWorker
	}
	defer func() { _ = conn.Close() }()

	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()

	socket, ok := conn.(*net.UnixConn)
	if !ok {
		return "", ErrReceiptWorker
	}

	_, err = socket.Write(data)
	if err != nil || socket.CloseWrite() != nil {
		return "", ErrReceiptUnreadable
	}

	text, err := io.ReadAll(io.LimitReader(socket, maxReceiptText+1))
	if err != nil {
		return "", ErrReceiptUnreadable
	}

	return boundedReceiptText(string(text))
}

// ServeReceiptPDFSocket accepts one receipt at a time and runs the existing bounded extractor.
func ServeReceiptPDFSocket(ctx context.Context, path, executable string) error {
	listener, err := openReceiptPDFSocket(ctx, path)
	if err != nil {
		return err
	}
	defer func() { _ = listener.Close() }()

	stop := context.AfterFunc(ctx, func() { _ = listener.Close() })
	defer stop()

	for ctx.Err() == nil {
		conn, err := listener.Accept()
		if err != nil {
			if ctx.Err() != nil {
				break
			}

			return fmt.Errorf("accept receipt: %w", err)
		}

		err = serveReceiptPDFRequest(ctx, conn, executable)
		if err != nil {
			return err
		}
	}

	return nil
}

func openReceiptPDFSocket(ctx context.Context, path string) (net.Listener, error) {
	err := removeStaleReceiptPDFSocket(ctx, path)
	if err != nil {
		return nil, err
	}

	var config net.ListenConfig

	listener, err := config.Listen(ctx, "unix", path)
	if err != nil {
		return nil, fmt.Errorf("listen for receipts: %w", err)
	}

	err = os.Chmod(path, receiptSocketPermissions)
	if err != nil {
		_ = listener.Close()

		return nil, fmt.Errorf("set receipt socket permissions: %w", err)
	}

	return listener, nil
}

func removeStaleReceiptPDFSocket(ctx context.Context, path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}

	if err != nil || info.Mode()&os.ModeSocket == 0 {
		return errReceiptSocketPath
	}

	var dialer net.Dialer

	dialer.Timeout = receiptSocketProbeTimeout

	conn, err := dialer.DialContext(ctx, "unix", path)
	if err == nil {
		_ = conn.Close()
	}

	if !errors.Is(err, syscall.ECONNREFUSED) {
		return errReceiptSocketRunning
	}

	err = os.Remove(path)
	if err != nil {
		return fmt.Errorf("remove stale receipt socket: %w", err)
	}

	return nil
}

// serveReceiptPDFRequest fails only when the extractor cannot be started, which ends the server.
func serveReceiptPDFRequest(ctx context.Context, conn net.Conn, executable string) error {
	defer func() { _ = conn.Close() }()

	ctx, cancel := context.WithTimeout(ctx, receiptTimeout)
	defer cancel()

	deadline, _ := ctx.Deadline()
	if conn.SetDeadline(deadline) != nil {
		return nil
	}

	data, valid := readReceiptPDFBytes(conn)
	if !valid {
		return nil
	}

	receipt, err := readPDFInWorker(ctx, executable, data)
	if errors.Is(err, ErrReceiptWorker) {
		return err
	}

	if err == nil {
		_, _ = io.WriteString(conn, receipt)
	}

	return nil
}
