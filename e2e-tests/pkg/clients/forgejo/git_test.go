package forgejo

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// newTestClient returns a ForgejoClient pointed at an httptest server whose
// handler serves the given status codes in order, and a recorder of the
// requests that reached the server.
func newTestClient(t *testing.T, statuses ...int) (*ForgejoClient, *[]int) {
	t.Helper()

	requests := &[]int{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if len(*requests) == len(statuses) {
			// The client made more requests than expected; keep answering with
			// the last status so the test fails on the request count instead of
			// hanging on a missing response.
			*requests = append(*requests, statuses[len(statuses)-1])
			w.WriteHeader(statuses[len(statuses)-1])
			return
		}
		*requests = append(*requests, statuses[len(*requests)])
		status := statuses[len(*requests)-1]
		w.WriteHeader(status)
		if r.Method == http.MethodPost && status == http.StatusCreated {
			// CreateFork unmarshals the response body into a Repository.
			if err := json.NewEncoder(w).Encode(map[string]any{"id": 1}); err != nil {
				t.Errorf("failed to encode fork response: %v", err)
			}
		}
	}))
	t.Cleanup(server.Close)

	fc, err := NewForgejoClient("test-token", server.URL, "test-org")
	if err != nil {
		t.Fatalf("failed to create Forgejo client: %v", err)
	}
	return fc, requests
}

func TestDeleteRepository(t *testing.T) {
	origBackoff := serverErrorRetryBackoff
	serverErrorRetryBackoff = 0
	t.Cleanup(func() { serverErrorRetryBackoff = origBackoff })

	tests := []struct {
		name             string
		statuses         []int
		wantErr          bool
		wantRequests     int
		wantErrorMessage string
	}{
		{
			name:         "success on first attempt",
			statuses:     []int{http.StatusNoContent},
			wantRequests: 1,
		},
		{
			name:         "404 is treated as success",
			statuses:     []int{http.StatusNotFound},
			wantRequests: 1,
		},
		{
			name:         "transient 500 is retried until success",
			statuses:     []int{http.StatusInternalServerError, http.StatusInternalServerError, http.StatusNoContent},
			wantRequests: 3,
		},
		{
			// STONEINTG-1952: Codeberg blanks the 500 response body for
			// non-admin callers; the error must still carry the HTTP status and
			// the request method and path so the failure is diagnosable.
			name:             "persistent 500 gives up after three attempts",
			statuses:         []int{http.StatusInternalServerError, http.StatusInternalServerError, http.StatusInternalServerError},
			wantErr:          true,
			wantRequests:     3,
			wantErrorMessage: "HTTP 500 DELETE /api/v1/repos/test-org/test-repo",
		},
		{
			name:         "4xx is not retried",
			statuses:     []int{http.StatusForbidden},
			wantErr:      true,
			wantRequests: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fc, requests := newTestClient(t, tt.statuses...)

			err := fc.DeleteRepository("test-org/test-repo")
			if (err != nil) != tt.wantErr {
				t.Fatalf("DeleteRepository() error = %v, wantErr %v", err, tt.wantErr)
			}
			if len(*requests) != tt.wantRequests {
				t.Errorf("got %d requests, want %d", len(*requests), tt.wantRequests)
			}
			if tt.wantErr && tt.wantErrorMessage != "" && err != nil {
				if got := err.Error(); !strings.Contains(got, tt.wantErrorMessage) {
					t.Errorf("error %q does not contain %q", got, tt.wantErrorMessage)
				}
			}
		})
	}
}

func TestForkRepository(t *testing.T) {
	origBackoff := serverErrorRetryBackoff
	serverErrorRetryBackoff = 0
	t.Cleanup(func() { serverErrorRetryBackoff = origBackoff })

	tests := []struct {
		name         string
		statuses     []int
		wantErr      bool
		wantRequests int
	}{
		{
			name:         "success on first attempt",
			statuses:     []int{http.StatusCreated},
			wantRequests: 1,
		},
		{
			name:         "transient 500 during fork creation is retried",
			statuses:     []int{http.StatusInternalServerError, http.StatusCreated},
			wantRequests: 2,
		},
		{
			name:         "persistent 500 during fork creation fails after retries",
			statuses:     []int{http.StatusInternalServerError, http.StatusInternalServerError, http.StatusInternalServerError},
			wantErr:      true,
			wantRequests: 3,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fc, requests := newTestClient(t, tt.statuses...)

			repo, err := fc.ForkRepository("source-org/source-repo", "test-org/target-repo")
			if (err != nil) != tt.wantErr {
				t.Fatalf("ForkRepository() error = %v, wantErr %v", err, tt.wantErr)
			}
			if len(*requests) != tt.wantRequests {
				t.Errorf("got %d requests, want %d", len(*requests), tt.wantRequests)
			}
			if !tt.wantErr && repo == nil {
				t.Error("expected a non-nil forked repository")
			}
		})
	}
}
