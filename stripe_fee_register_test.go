package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestStripeFeeRegisterReservesOnceAcrossConcurrentRuns(t *testing.T) {
	t.Parallel()

	path := feeRegisterFixtureDir(t, fixtureCompany)
	first := openTestFeeRegister(t, path)
	second := openTestFeeRegister(t, path)

	result := make(chan error, 2)
	go func() { result <- recordStripeFee(first, fixtureRef, false) }()
	go func() { result <- recordStripeFee(second, fixtureRef, false) }()

	reserved := 0

	for range 2 {
		err := <-result
		switch {
		case err == nil:
			reserved++
		case errors.Is(err, errStripeReview):
		default:
			t.Fatal(err)
		}
	}

	if reserved != 1 {
		t.Fatalf("%d imports received a new reservation", reserved)
	}

	err := recordStripeFee(second, fixtureRef, true)
	if err != nil {
		t.Fatal(err)
	}
}

func TestStripeFeeRegisterRefusesAnotherMode(t *testing.T) {
	t.Parallel()

	path := feeRegisterFixtureDir(t, fixtureCompany)

	root, err := openStripeFeeRegister(path, fixtureCompany, true)
	if root != nil {
		_ = root.Close()
	}

	if !errors.Is(err, errStripeRegister) {
		t.Fatal("the test register accepted live writes")
	}
}

func openTestFeeRegister(t *testing.T, path string) *os.Root {
	t.Helper()

	root, err := openStripeFeeRegister(path, fixtureCompany, false)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = root.Close() })

	return root
}

func feeRegisterFixtureDir(t *testing.T, company string) string {
	t.Helper()

	binding := "bookkeeper-stripe-fees-v1\n" + company + "\ntest"

	return filepath.Dir(feeSecretFile(t, stripeRegisterMetadata, binding))
}
