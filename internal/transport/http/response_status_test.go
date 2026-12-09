package http

import (
	"net/http"
	"testing"
)

func TestResponseStatusTracksAttemptsAndIsolatesCalls(t *testing.T) {
	ctx := t.Context()
	RecordResponseStatus(ctx, http.StatusOK)
	if ReceivedStatus(ctx) != 0 {
		t.Fatal("a context without a record acquired a status")
	}
	call := TrackResponseStatus(ctx, false)
	attempt := TrackResponseStatus(call, true)
	RecordResponseStatus(attempt, http.StatusServiceUnavailable)
	if ReceivedStatus(attempt) != http.StatusServiceUnavailable || ReceivedStatus(call) != http.StatusServiceUnavailable {
		t.Fatal("attempt status did not reach its logical call")
	}
	nested := TrackResponseStatus(attempt, false)
	RecordResponseStatus(nested, http.StatusCreated)
	if ReceivedStatus(call) != http.StatusServiceUnavailable || ReceivedStatus(nested) != http.StatusCreated {
		t.Fatal("independent nested call overwrote its caller")
	}
	RecordResponseStatus(call, 0)
	if ReceivedStatus(call) != 0 || ReceivedStatus(attempt) != http.StatusServiceUnavailable {
		t.Fatal("resetting for a retry changed the status of the completed attempt")
	}
}
