package catalog

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"
)

func TestContinuationStopsRawCursorLoopsAndAllowsRetry(t *testing.T) {
	for _, cycle := range []bool{false, true} {
		t.Run(fmt.Sprintf("cycle=%t", cycle), func(t *testing.T) {
			var calls atomic.Int32
			client := fixtureClient(t, func(w http.ResponseWriter, r *http.Request) {
				n := calls.Add(1)
				var response object
				switch {
				case n == 1:
					response = continuationResponse("raw-first", "", false)
				case cycle && n == 2:
					response = continuationResponse("raw-second", "", true)
				case n == 2 || cycle && n == 3:
					// Return the query cursor in command form. Its local handle
					// would be fresh even though the upstream cursor is not.
					response = object{"onResponseReceivedActions": []any{object{"appendContinuationItemsAction": object{
						"continuationItems": []any{playlistContinuationItem("raw-first")},
					}}}}
				default:
					response = catalogResponse(responsiveSong("def456ABC_-", "Recovered"))
				}
				_ = json.NewEncoder(w).Encode(response)
			})
			page, err := client.Home(t.Context())
			if err != nil || page.Continuation == "" || page.Continuation == "raw-first" {
				t.Fatal("initial handle lost or exposed the raw cursor")
			}
			if cycle {
				page, err = client.Continue(t.Context(), page.Continuation)
				if err != nil || page.Continuation == "" {
					t.Fatal("a fresh cursor was rejected")
				}
			}
			stalled, err := client.Continue(t.Context(), page.Continuation)
			if !errors.Is(err, ErrStalledContinuation) || stalled.Continuation != "" {
				t.Fatalf("cycle produced another handle: %+v, %v", stalled, err)
			}
			last, err := client.Continue(t.Context(), page.Continuation)
			if err != nil || len(last.Items) != 1 || last.Items[0].Title != "Recovered" || last.Continuation != "" {
				t.Fatalf("a failed request consumed its handle: %+v, %v", last, err)
			}
		})
	}
}

func TestContinuationBoundsOnlyConsecutiveEmptyPages(t *testing.T) {
	var calls atomic.Int32
	client := fixtureClient(t, func(w http.ResponseWriter, r *http.Request) {
		n := int(calls.Add(1)) - 1
		if n == 0 || n == maxEmptyContinuations {
			_ = json.NewEncoder(w).Encode(continuationResponse(fmt.Sprintf("cursor-%d", n), "", false))
			return
		}
		// Home query continuations repeat the original browse payload.
		// A valid empty continuation is different from an empty initial Home.
		shelf := object{"contents": []any{}}
		setPlaylistCursor(shelf, fmt.Sprintf("cursor-%d", n), true)
		_ = json.NewEncoder(w).Encode(object{"continuationContents": object{"musicShelfContinuation": shelf}})
	})
	page, err := client.Home(t.Context())
	for i := 1; i <= 2*maxEmptyContinuations; i++ {
		if err != nil || page.Continuation == "" || len(page.Items) != 0 && (i-1)%maxEmptyContinuations != 0 {
			t.Fatalf("valid intermediate page %d rejected: %+v, %v", i-1, page, err)
		}
		page, err = client.Continue(t.Context(), page.Continuation)
	}
	if !errors.Is(err, ErrStalledContinuation) || page.Continuation != "" {
		t.Fatal("a stream of distinct empty cursors continued without bound")
	}
}
