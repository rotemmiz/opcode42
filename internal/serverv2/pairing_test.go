package serverv2

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/rotemmiz/opcode42/internal/auth"
)

func TestPairingRedemptionIsSingleUseAndExpires(t *testing.T) {
	current := time.Now()
	pairing := &pairingRoutes{
		config: auth.Config{Username: "opencode", Password: "pairing-fixture"},
		codes:  map[string]time.Time{"fresh": current.Add(time.Minute), "expired": current.Add(-time.Minute)},
	}
	router := chi.NewRouter()
	router.Get(pairingPrefix+"{code}", pairing.redeem)
	redeem := func(code string) int {
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, pairingPrefix+code, nil))
		return response.Code
	}
	if status := redeem("expired"); status != http.StatusUnauthorized {
		t.Fatalf("expired code returned %d", status)
	}
	const attempts = 8
	var workers sync.WaitGroup
	statuses := make(chan int, attempts)
	for range attempts {
		workers.Go(func() { statuses <- redeem("fresh") })
	}
	workers.Wait()
	close(statuses)
	successes := 0
	for status := range statuses {
		switch status {
		case http.StatusOK:
			successes++
		case http.StatusUnauthorized:
		default:
			t.Fatalf("unexpected redemption status %d", status)
		}
	}
	if successes != 1 {
		t.Fatalf("one code produced %d successful redemptions", successes)
	}
}
