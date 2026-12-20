package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
)

const (
	stripeRegisterMetadata = "stripe-fee-register"
	stripeMarkerMode       = 0o600
)

var (
	errStripeRegister = errors.New(
		"stripe fee register unavailable or scoped to another company or mode",
	)
	errStripeReview = errors.New("recorded Stripe fees need reconciliation in Numina")
)

func stripeRegisterBinding(company string, live bool) string {
	mode := "test"
	if live {
		mode = "live"
	}

	return "bookkeeper-stripe-fees-v1\n" + company + "\n" + mode + "\n"
}

func openStripeFeeRegister(path, company string, live bool) (*os.Root, error) {
	root, err := os.OpenRoot(path)
	if err != nil {
		return nil, errStripeRegister
	}

	expected := stripeRegisterBinding(company, live)

	marker, err := root.Lstat(stripeRegisterMetadata)
	if err != nil || !marker.Mode().IsRegular() || marker.Size() != int64(len(expected)) {
		_ = root.Close()

		return nil, errStripeRegister
	}

	binding, err := root.ReadFile(stripeRegisterMetadata)
	if err != nil || string(binding) != expected {
		_ = root.Close()

		return nil, errStripeRegister
	}

	return root, nil
}

// A marker is written before submission. Both a crash during submission and a
// provider-side deletion leave it behind. Only a positive provider read can
// then clear the uncertainty for this run.
func recordStripeFee(root *os.Root, reference string, hasEntry bool) error {
	sum := sha256.Sum256([]byte(reference))
	name := hex.EncodeToString(sum[:])

	marker, err := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, stripeMarkerMode)
	if errors.Is(err, os.ErrExist) {
		return checkStripeFeeMarker(root, name, hasEntry)
	}

	if err != nil || errors.Join(marker.Sync(), marker.Close()) != nil {
		return errStripeRegister
	}

	directory, err := root.Open(".")
	if err != nil || errors.Join(directory.Sync(), directory.Close()) != nil {
		return errStripeRegister
	}

	return nil
}

func checkStripeFeeMarker(root *os.Root, name string, hasEntry bool) error {
	marker, err := root.Lstat(name)
	if err != nil || !marker.Mode().IsRegular() || marker.Size() != 0 {
		return errStripeRegister
	}

	if !hasEntry {
		return errStripeReview
	}

	return nil
}
