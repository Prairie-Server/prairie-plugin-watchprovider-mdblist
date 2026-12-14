package provider

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	pluginv1 "github.com/prairie-server/prairie-plugin-sdk/pkg/pluginproto/prairie/plugin/v1"
)

const (
	faultInvalidCredential = pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_INVALID_CREDENTIAL
	faultInvalidRequest    = pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_INVALID_REQUEST
	faultTemporary         = pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_TEMPORARY
)

func failingServer(t *testing.T, status int, only string) *Server {
	t.Helper()
	return newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if only != "" && r.URL.Path != only {
			writeJSON(w, `[]`)
			return
		}
		w.WriteHeader(status)
	})
}

// Every RPC authenticates first, so a missing API key or a foreign
// capability must fault before any request reaches MDBList.
func TestRPCsRejectUnauthenticatedContextBeforeAnyRequest(t *testing.T) {
	s := newTestServer(t, func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected upstream request %s", r.URL.Path)
	})
	contexts := map[string]*pluginv1.WatchSyncAuthenticatedContext{
		"empty key":          authContext("  "),
		"foreign capability": {CapabilityId: "other", Credentials: &pluginv1.WatchSyncCredentials{AccessToken: testKey}},
	}
	for name, auth := range contexts {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			faults := map[string]*pluginv1.WatchSyncFault{}
			lists, _ := s.ListCustomLists(ctx, &pluginv1.WatchSyncCustomListServiceListCustomListsRequest{Context: auth})
			faults["ListCustomLists"] = lists.GetFault()
			items, _ := s.ListCustomListItems(ctx, &pluginv1.WatchSyncCustomListServiceListCustomListItemsRequest{Context: auth, ListUrl: "https://mdblist.com/lists/1/json"})
			faults["ListCustomListItems"] = items.GetFault()
			state, _ := s.ListRemoteState(ctx, &pluginv1.WatchSyncListRemoteStateRequest{Context: auth})
			faults["ListRemoteState"] = state.GetFault()
			apply, _ := s.ApplyEvents(ctx, &pluginv1.WatchSyncApplyEventsRequest{Context: auth})
			faults["ApplyEvents"] = apply.GetFault()
			refresh, _ := s.RefreshCredentials(ctx, &pluginv1.WatchSyncRefreshCredentialsRequest{Context: auth})
			faults["RefreshCredentials"] = refresh.GetFault()
			for rpc, fault := range faults {
				if fault == nil {
					t.Errorf("%s returned no fault", rpc)
				}
			}
		})
	}
}

func TestExchangeAPIKeyRejectsForeignCapability(t *testing.T) {
	s := newTestServer(t, func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected upstream request %s", r.URL.Path)
	})
	response, _ := s.ExchangeAPIKey(context.Background(), &pluginv1.WatchSyncExchangeAPIKeyRequest{CapabilityId: "other", ApiKey: testKey})
	if response.GetFault() == nil {
		t.Fatalf("response = %v, want a fault", response)
	}
}

func TestListCustomListsFaultsWhenAnUpstreamReadFails(t *testing.T) {
	cases := []struct {
		name   string
		path   string
		status int
		want   pluginv1.WatchSyncFaultCode
		body   map[string]string
	}{
		{name: "own lists rejected", path: "/lists/user", status: http.StatusUnauthorized, want: faultInvalidCredential},
		{name: "liked lists outage", path: "/lists/liked", status: http.StatusInternalServerError, want: faultTemporary,
			body: map[string]string{"/lists/user": `[{"id":1,"user_name":"alice","slug":"a","name":"A","mediatype":"movie"}]`}},
		{name: "user lookup outage", path: "/user", status: http.StatusInternalServerError, want: faultTemporary,
			body: map[string]string{"/lists/user": `[{"id":1,"user_name":"","slug":"a","name":"A","mediatype":"movie"}]`, "/lists/liked": `{"lists":[]}`}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == tc.path {
					w.WriteHeader(tc.status)
					return
				}
				writeJSON(w, tc.body[r.URL.Path])
			})
			response := listCustomLists(t, s)
			if response.GetFault().GetCode() != tc.want || len(response.GetLists()) != 0 {
				t.Fatalf("response = %v, want only a %v fault", response, tc.want)
			}
		})
	}
}

func TestListCustomListItemsRejectsNegativeMaxItems(t *testing.T) {
	s := newTestServer(t, func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected upstream request %s", r.URL.Path)
	})
	response, _ := s.ListCustomListItems(context.Background(), &pluginv1.WatchSyncCustomListServiceListCustomListItemsRequest{
		Context: authContext(testKey), ListUrl: "https://mdblist.com/lists/4242/json", MaxItems: -1,
	})
	if response.GetFault().GetCode() != faultInvalidRequest || len(response.GetItems()) != 0 {
		t.Fatalf("response = %v, want an INVALID_REQUEST fault", response)
	}
}

func TestListCustomListItemsSkipsItemsWithoutExternalIDs(t *testing.T) {
	s := newTestServer(t, func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, `{"movies":[{"title":"No IDs","mediatype":"movie","rank":1},`+movieItem("101", 2)+`],"pagination":{"has_more":false}}`)
	})
	result := listItemsAll(t, s, "https://mdblist.com/lists/4242/json", 0)
	if result.fault != nil || itemKeys(result.items) != "movie:101:2" {
		t.Fatalf("traversal = %+v, want only the item with an ID", result)
	}
}

func TestListRemoteStateRejectsMalformedTokens(t *testing.T) {
	s := newTestServer(t, func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected upstream request %s", r.URL.Path)
	})
	cases := map[string]struct {
		kind  pluginv1.WatchSyncRemoteStateKind
		token string
	}{
		"watched not base64":   {kindWatched, "!!!"},
		"watchlist not base64": {kindWatchlist, "!!!"},
		"progress takes none":  {kindProgress, encodePageToken(pageToken{Kind: tokenKindWatched, Cursor: "c"})},
		"stray list ids":       {kindWatched, encodePageToken(pageToken{Kind: tokenKindWatched, Cursor: "c", Lists: []int{1}})},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			response, _ := s.ListRemoteState(context.Background(), &pluginv1.WatchSyncListRemoteStateRequest{
				Context: authContext(testKey), StateKinds: []pluginv1.WatchSyncRemoteStateKind{tc.kind}, PageToken: tc.token,
			})
			if response.GetFault().GetCode() != faultInvalidRequest || len(response.GetItems()) != 0 {
				t.Fatalf("response = %v, want an INVALID_REQUEST fault", response)
			}
		})
	}
}

func TestCustomListTokenPositionMustNameAList(t *testing.T) {
	cases := map[string]struct {
		token pageToken
		valid bool
	}{
		"first list":        {pageToken{Kind: tokenKindCustomList, Lists: []int{5, 6}, Index: 0}, true},
		"second list":       {pageToken{Kind: tokenKindCustomList, Lists: []int{5, 6}, Index: 1}, true},
		"index past lists":  {pageToken{Kind: tokenKindCustomList, Lists: []int{5, 6}, Index: 2}, false},
		"negative index":    {pageToken{Kind: tokenKindCustomList, Lists: []int{5}, Index: -1}, false},
		"no lists":          {pageToken{Kind: tokenKindCustomList}, false},
		"non-positive list": {pageToken{Kind: tokenKindCustomList, Lists: []int{5, 0}, Index: 0}, false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, fault := decodePageToken(encodePageToken(tc.token), tokenKindCustomList)
			if (fault == nil) != tc.valid {
				t.Fatalf("fault = %v, want valid=%v", fault, tc.valid)
			}
		})
	}
}

func TestListRemoteStateFaultsWhenUpstreamFails(t *testing.T) {
	for _, kind := range []pluginv1.WatchSyncRemoteStateKind{kindWatched, kindProgress, kindWatchlist} {
		t.Run(kind.String(), func(t *testing.T) {
			s := failingServer(t, http.StatusUnauthorized, "")
			result := listAll(t, s, kind)
			if result.fault.GetCode() != faultInvalidCredential || len(result.items) != 0 {
				t.Fatalf("traversal = %+v, want an INVALID_CREDENTIAL fault", result)
			}
		})
	}
}

func TestPaginationFaultsAreTemporary(t *testing.T) {
	cases := map[string]string{
		"more pages without items": `{"movies":[],"shows":[],"pagination":{"has_more":true}}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			s := newTestServer(t, func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, body) })
			result := listAll(t, s, kindWatchlist)
			if result.fault.GetCode() != faultTemporary || !strings.Contains(result.fault.GetSafeMessage(), "without returning items") {
				t.Fatalf("traversal = %+v, want a TEMPORARY pagination fault", result)
			}
		})
	}
}

// Without a pagination block, a full page means more may follow and a short
// page ends the traversal.
func TestWatchlistWithoutPaginationBlockContinuesOnFullPage(t *testing.T) {
	var requests []string
	s := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r.URL.RawQuery)
		if r.URL.Query().Get("offset") == "" {
			var items []string
			for i := 1; i <= syncPageLimit; i++ {
				items = append(items, `{"id":`+itoa(i)+`,"title":"T","mediatype":"movie","imdb_id":"tt`+itoa(1000000+i)+`"}`)
			}
			writeJSON(w, `{"movies":[`+strings.Join(items, ",")+`]}`)
			return
		}
		writeJSON(w, `{"movies":[{"id":5000,"title":"Last","mediatype":"movie","imdb_id":"tt5000000"}]}`)
	})
	result := listAll(t, s, kindWatchlist)
	if result.fault != nil || !result.complete || result.pages != 2 || len(result.items) != syncPageLimit+1 {
		t.Fatalf("traversal = %+v (requests %v), want two pages and %d items", result, requests, syncPageLimit+1)
	}
	if !strings.Contains(requests[1], "offset=1000") {
		t.Fatalf("second request = %q, want offset=1000", requests[1])
	}
}

func itoa(n int) string {
	encoded, _ := json.Marshal(n)
	return string(encoded)
}

func TestWatchedAndProgressDropRowsWithoutUsableIdentity(t *testing.T) {
	s := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/sync/playback" {
			writeJSON(w, `[{"progress":40,"paused_at":"2025-11-01T08:30:00Z","movie":{"title":"No IDs","ids":{}}},
				{"progress":40,"paused_at":"2025-11-01T08:30:00Z","movie":{"title":"Kept","ids":{"tmdb":278}}}]`)
			return
		}
		writeJSON(w, `{
			"movies":[
				{"last_watched_at":"2025-10-21T12:00:00Z","movie":{"title":"No IDs","ids":{}}},
				{"movie":{"title":"Never watched","ids":{"tmdb":1}}},
				{"last_watched_at":"2025-10-21T12:00:00Z","movie":{"title":"Kept","ids":{"tmdb":2}}}],
			"episodes":[
				{"last_watched_at":"2025-10-21T12:00:00Z","season":1,"number":1,"show":{"title":"No IDs","ids":{}}},
				{"season":1,"number":2,"ids":{"tmdb":3},"show":{"title":"Never watched","ids":{"tmdb":4}}},
				{"last_watched_at":"2025-10-21T12:00:00Z","season":1,"number":3,"ids":{"tmdb":5},"show":{"title":"Kept","ids":{"tmdb":6}}}],
			"pagination":{"has_more":false}}`)
	})
	if result := listAll(t, s, kindWatched); result.fault != nil || len(result.items) != 2 {
		t.Fatalf("watched = %+v, want the two watched rows with identities", result)
	}
	if result := listAll(t, s, kindProgress); result.fault != nil || len(result.items) != 1 ||
		result.items[0].GetProviderItemKey() != "tmdb:278" {
		t.Fatalf("progress = %+v, want only the row with an identity", result)
	}
}

func TestWatchlistSkipsTitlesWithoutExternalIDs(t *testing.T) {
	s := newTestServer(t, func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, `{"movies":[{"title":"No IDs","mediatype":"movie"},{"id":278,"title":"Kept","mediatype":"movie","imdb_id":"tt0111161"}],"pagination":{"has_more":false}}`)
	})
	result := listAll(t, s, kindWatchlist)
	if result.fault != nil || len(result.items) != 1 || result.items[0].GetMedia().GetTitle() != "Kept" {
		t.Fatalf("traversal = %+v, want only the title with an ID", result)
	}
}

func TestModelsRejectMalformedJSON(t *testing.T) {
	targets := map[string]func() any{
		"ids":             func() any { return &mdblistIDs{} },
		"watched movie":   func() any { return &mdblistWatchedMovie{} },
		"watched episode": func() any { return &mdblistWatchedEpisode{} },
		"list lookup":     func() any { return &mdblistListLookup{} },
	}
	for name, target := range targets {
		t.Run(name, func(t *testing.T) {
			if err := json.Unmarshal([]byte(`"not an object"`), target()); err == nil {
				t.Fatal("error = nil, want a decode error")
			}
		})
	}
}

func TestListLookupErrorShapes(t *testing.T) {
	cases := []struct {
		name, body string
		wantErr    bool
		refused    bool
	}{
		{name: "numeric error counts as a refusal", body: `{"error":403}`, refused: true},
		{name: "empty error list is neither", body: `{"error":[]}`, wantErr: true},
		{name: "empty object is neither", body: `{}`, wantErr: true},
		{name: "text error is a refusal", body: `{"error":"private"}`, refused: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var lookup mdblistListLookup
			err := json.Unmarshal([]byte(tc.body), &lookup)
			if (err != nil) != tc.wantErr || lookup.refused != tc.refused {
				t.Fatalf("err = %v, refused = %v; want err=%v refused=%v", err, lookup.refused, tc.wantErr, tc.refused)
			}
		})
	}
}
