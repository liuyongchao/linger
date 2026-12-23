package app

import (
	"testing"

	httpapi "github.com/simplexai-labs/linger/contracts-go/teamhubpublic"
)

func TestNeedsCcdtSignIn(t *testing.T) {
	failed := func(code string) httpapi.CcdtComputerStatus {
		return httpapi.CcdtComputerStatus{State: httpapi.CcdtComputerStateFailed, Error: &httpapi.CcdtError{Code: code}}
	}
	for code, want := range map[string]bool{
		"CCDT_NOT_CONFIGURED":    true,
		"CCDT_LOGIN_FAILED":      true,
		"CCDT_CONNECTION_FAILED": true,
		"CCDT_TIMEOUT":           false,
		"CCDT_FAILED":            false,
	} {
		if got := needsCcdtSignIn(failed(code)); got != want {
			t.Errorf("%s: got %v, want %v", code, got, want)
		}
	}
	if needsCcdtSignIn(httpapi.CcdtComputerStatus{State: httpapi.CcdtComputerStateReady}) {
		t.Error("a ready Computer must not sign in again")
	}
	if needsCcdtSignIn(httpapi.CcdtComputerStatus{State: httpapi.CcdtComputerStateFailed}) {
		t.Error("a failure without a code must not sign in again")
	}
}
