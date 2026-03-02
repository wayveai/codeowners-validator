package check_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/google/go-github/v41/github"
	"github.com/mszostok/codeowners-validator/internal/check"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNoRetryOn4xxError(t *testing.T) {
	// Test that 4xx errors (like 401) are not retried
	callCount := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		callCount++
		if callCount == 1 {
			// First call: ListTeams succeeds
			w.WriteHeader(http.StatusOK)
			w.Write([]byte(`[{"id":1,"slug":"test-team","name":"Test Team"}]`))
			return
		}
		// Subsequent calls: Always return 401 (should not retry)
		w.WriteHeader(http.StatusUnauthorized)
		w.Write([]byte(`{"message":"Bad credentials"}`))
	}))
	defer server.Close()

	client := github.NewClient(nil)
	baseURL, _ := url.Parse(server.URL + "/")
	client.BaseURL = baseURL
	client.UploadURL = baseURL

	ownerCheck, err := check.NewValidOwner(check.ValidOwnerConfig{
		Repository: "org/repo",
	}, client, false)
	require.NoError(t, err)

	ctx := context.Background()
	output, err2 := ownerCheck.Check(ctx, LoadInput("* @org/test-team"))
	
	// Should have issues reported (authorization error), not retry
	// The Check method returns issues in Output, not as errors
	assert.NoError(t, err2) // Check method itself doesn't error
	assert.NotEmpty(t, output.Issues, "Should report authorization error as issue")
	// Should only make 2 calls (ListTeams + one IsTeamRepoBySlug attempt)
	assert.Equal(t, 2, callCount, "Should not retry on 4xx errors")
}

func TestRetryBackoffTiming(t *testing.T) {
	// Test that backoff timing is correct (2s, 4s, 8s)
	callTimes := []time.Time{}
	callCount := 0
	
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		callTimes = append(callTimes, time.Now())
		callCount++
		
		if callCount == 1 {
			// First call: ListTeams succeeds
			w.WriteHeader(http.StatusOK)
			w.Write([]byte(`[{"id":1,"slug":"test-team","name":"Test Team"}]`))
			return
		}
		// Calls 2-4: Return 502 to trigger retries (maxRetries=3, so 3 attempts total)
		if callCount <= 4 {
			w.WriteHeader(http.StatusBadGateway)
		} else {
			// Call 5: Success
			w.WriteHeader(http.StatusOK)
			w.Write([]byte(`{"permissions":{"push":true}}`))
		}
		w.Write([]byte("{}"))
	}))
	defer server.Close()

	client := github.NewClient(nil)
	baseURL, _ := url.Parse(server.URL + "/")
	client.BaseURL = baseURL
	client.UploadURL = baseURL

	ownerCheck, err := check.NewValidOwner(check.ValidOwnerConfig{
		Repository: "org/repo",
	}, client, false)
	require.NoError(t, err)

	ctx := context.Background()
	startTime := time.Now()
	_, err2 := ownerCheck.Check(ctx, LoadInput("* @org/test-team"))
	duration := time.Since(startTime)
	
	// Should eventually succeed
	assert.NoError(t, err2)
	
	// Verify backoff timing: should have delays of ~2s, ~4s between retries
	// We check IsTeamRepoBySlug calls (calls 2-5)
	// Note: maxRetries=3 means 3 attempts total, so delays are: 2s, 4s (not 8s)
	if len(callTimes) >= 4 {
		// First retry delay (between call 2 and 3) - 2s backoff
		delay1 := callTimes[2].Sub(callTimes[1])
		assert.GreaterOrEqual(t, delay1, 1800*time.Millisecond, "First backoff should be ~2s")
		assert.LessOrEqual(t, delay1, 2500*time.Millisecond, "First backoff should be ~2s")
		
		// Second retry delay (between call 3 and 4) - 4s backoff
		if len(callTimes) >= 4 {
			delay2 := callTimes[3].Sub(callTimes[2])
			assert.GreaterOrEqual(t, delay2, 3800*time.Millisecond, "Second backoff should be ~4s")
			assert.LessOrEqual(t, delay2, 4500*time.Millisecond, "Second backoff should be ~4s")
		}
	}
	
	// Total duration should reflect the backoffs (2s + 4s = 6s minimum)
	assert.Greater(t, duration, 5*time.Second, "Total duration should include backoff delays")
}

func TestRetryOn5xxErrors_AllFunctions(t *testing.T) {
	// Test that all three functions retry on 5xx errors (502, 503, 504, etc.)
	tests := []struct {
		name       string
		statusCode int
		testCase   string
		codeowners string
	}{
		{
			name:       "ListTeams retries on 502",
			statusCode: http.StatusBadGateway,
			testCase:   "listTeams",
			codeowners: "* @org/test-team",
		},
		{
			name:       "IsTeamRepoBySlug retries on 503",
			statusCode: http.StatusServiceUnavailable,
			testCase:   "isTeamRepoBySlug",
			codeowners: "* @org/test-team",
		},
		{
			name:       "Users.Get retries on 504",
			statusCode: http.StatusGatewayTimeout,
			testCase:   "usersGet",
			codeowners: "* @testuser",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			callCount := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				callCount++
				path := r.URL.Path

				// Handle ListTeams call (initOrgListTeams)
				if path == "/orgs/org/teams" {
					if callCount == 1 {
						// First call returns 5xx error
						w.WriteHeader(tt.statusCode)
					} else {
						// Retry succeeds
						w.WriteHeader(http.StatusOK)
						w.Write([]byte(`[{"id":1,"slug":"test-team","name":"Test Team"}]`))
					}
					return
				}

				// Handle IsTeamRepoBySlug call (validateTeam)
				if path == "/orgs/org/teams/test-team/repos/org/repo" {
					if callCount <= 2 {
						// First attempts return 5xx error
						w.WriteHeader(tt.statusCode)
					} else {
						// Retry succeeds
						w.WriteHeader(http.StatusOK)
						w.Write([]byte(`{"permissions":{"push":true}}`))
					}
					return
				}

				// Handle Users.Get call (validateGitHubUser)
				if path == "/users/testuser" {
					if callCount <= 2 {
						// First attempts return 5xx error
						w.WriteHeader(tt.statusCode)
					} else {
						// Retry succeeds
						w.WriteHeader(http.StatusOK)
						w.Write([]byte(`{"login":"testuser","id":1}`))
					}
					return
				}

				// Handle ListMembers call (initOrgListMembers)
				if path == "/orgs/org/members" {
					w.WriteHeader(http.StatusOK)
					w.Write([]byte(`[{"login":"testuser","id":1}]`))
					return
				}

				w.WriteHeader(http.StatusOK)
				w.Write([]byte("{}"))
			}))
			defer server.Close()

			client := github.NewClient(nil)
			baseURL, _ := url.Parse(server.URL + "/")
			client.BaseURL = baseURL
			client.UploadURL = baseURL

			ownerCheck, err := check.NewValidOwner(check.ValidOwnerConfig{
				Repository: "org/repo",
			}, client, false)
			require.NoError(t, err)

			ctx := context.Background()
			_, err2 := ownerCheck.Check(ctx, LoadInput(tt.codeowners))

			assert.NoError(t, err2, "Should eventually succeed after retries")
			assert.Greater(t, callCount, 1, "Should have made multiple API calls due to retries")
		})
	}
}
