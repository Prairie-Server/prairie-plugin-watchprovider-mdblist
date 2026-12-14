package provider

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	pluginv1 "github.com/prairie-server/prairie-plugin-sdk/pkg/pluginproto/prairie/plugin/v1"
	"google.golang.org/protobuf/proto"
)

// requestLog records "path?query" for every request, without the API key.
type requestLog struct {
	mu       sync.Mutex
	requests []string
}

func (l *requestLog) record(r *http.Request) {
	query := r.URL.Query()
	query.Del("apikey")
	l.mu.Lock()
	defer l.mu.Unlock()
	l.requests = append(l.requests, strings.TrimSuffix(r.URL.Path+"?"+query.Encode(), "?"))
}

func (l *requestLog) assert(t *testing.T, want ...string) {
	t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	if strings.Join(l.requests, "\n") != strings.Join(want, "\n") {
		t.Fatalf("requests:\n%s\nwant:\n%s", strings.Join(l.requests, "\n"), strings.Join(want, "\n"))
	}
}

func listCustomLists(t *testing.T, s *Server) *pluginv1.WatchSyncCustomListServiceListCustomListsResponse {
	t.Helper()
	response, err := s.ListCustomLists(context.Background(), &pluginv1.WatchSyncCustomListServiceListCustomListsRequest{Context: authContext(testKey)})
	if err != nil {
		t.Fatalf("ListCustomLists: %v", err)
	}
	return response
}

func TestListCustomListsMergesTwinsAndLikedLists(t *testing.T) {
	var log requestLog
	s := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		log.record(r)
		switch r.URL.Path {
		case "/lists/user":
			writeJSON(w, `[
				{"id":1,"user_name":"","name":"Weekend","slug":"weekend","mediatype":"movie","items":10,"type":"static","dynamic":false,"private":true},
				{"id":2,"user_name":null,"name":"Weekend","slug":"weekend","mediatype":"show","items":5,"type":"dynamic","dynamic":true,"private":false},
				{"id":3,"user_name":"alice","name":"Mixed","slug":"mixed","mediatype":null,"items":7,"type":"static"}
			]`)
		case "/lists/liked":
			// Paged with limit and offset: the last two arrive on the next page.
			if r.URL.Query().Get("offset") == "0" {
				writeJSON(w, `{"lists":[
					{"id":3,"user_name":"alice","name":"Mixed","slug":"mixed","mediatype":null,"items":7},
					{"id":9,"user_name":"bob","name":"Top Horror","slug":"top-horror","mediatype":"movie","items":100,"type":"dynamic","dynamic":true}
				],"pagination":{"has_more":true}}`)
				return
			}
			writeJSON(w, `{"lists":[
				{"id":10,"user_name":"bob","name":"Imported","slug":"imported","type":"external","items":4},
				{"id":11,"user_name":"","name":"Nameless","slug":"nameless","mediatype":"movie","items":1}
			],"pagination":{"has_more":false}}`)
		case "/user":
			writeJSON(w, `{"user_id":7,"username":"alice"}`)
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})
	response := listCustomLists(t, s)
	want := []*pluginv1.WatchSyncCustomList{
		{
			Url: "https://mdblist.com/lists/alice/weekend", Name: "Weekend",
			MediaTypes: []pluginv1.WatchSyncMediaType{mediaMovie, mediaSeries},
			ItemCount:  15, Private: true, Dynamic: true, Owned: true,
		},
		{
			Url: "https://mdblist.com/lists/alice/mixed", Name: "Mixed",
			MediaTypes: []pluginv1.WatchSyncMediaType{mediaMovie, mediaSeries},
			ItemCount:  7, Owned: true,
		},
		{
			Url: "https://mdblist.com/lists/bob/top-horror", Name: "Top Horror",
			MediaTypes: []pluginv1.WatchSyncMediaType{mediaMovie},
			ItemCount:  100, Dynamic: true,
		},
	}
	if response.GetFault() != nil || len(response.GetLists()) != len(want) {
		t.Fatalf("response = %v, want %d lists", response, len(want))
	}
	for index, list := range response.GetLists() {
		if !proto.Equal(list, want[index]) {
			t.Errorf("list %d = %v, want %v", index, list, want[index])
		}
	}
	log.assert(t, "/lists/user", "/lists/liked?limit=100&offset=0", "/lists/liked?limit=100&offset=2", "/user")
}

// MDBList doesn't document /lists/liked, so losing it keeps the
// account's own lists, and /user is read only for a list without a user name.
func TestListCustomListsWithoutLikedListsOrUserLookup(t *testing.T) {
	var log requestLog
	s := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		log.record(r)
		if r.URL.Path == "/lists/liked" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		writeJSON(w, `[{"id":1,"user_name":"alice","name":"Weekend","slug":"weekend","mediatype":"movie","items":10}]`)
	})
	response := listCustomLists(t, s)
	if response.GetFault() != nil || len(response.GetLists()) != 1 ||
		response.GetLists()[0].GetUrl() != "https://mdblist.com/lists/alice/weekend" {
		t.Fatalf("response = %v, want the account's own list", response)
	}
	log.assert(t, "/lists/user", "/lists/liked?limit=100&offset=0")
}

func TestParseListURL(t *testing.T) {
	cases := []struct {
		raw  string
		want listRef
		ok   bool
	}{
		{"https://mdblist.com/lists/alice/weekend", listRef{user: "alice", slug: "weekend"}, true},
		{"http://www.mdblist.com/lists/alice/weekend/", listRef{user: "alice", slug: "weekend"}, true},
		{"https://MDBList.com/lists/alice/weekend/json", listRef{user: "alice", slug: "weekend"}, true},
		{"https://mdblist.com/lists/alice/weekend/json/?sort=rank#top", listRef{user: "alice", slug: "weekend"}, true},
		{" https://mdblist.com/lists/Alice%20B/weekend ", listRef{user: "Alice B", slug: "weekend"}, true},
		{"https://mdblist.com/lists/4242", listRef{id: 4242}, true},
		{"https://mdblist.com/lists/4242/json", listRef{id: 4242}, true},
		{"https://mdblist.com/lists/alice/json", listRef{user: "alice", slug: "json"}, true},
		{"https://mdblist.com/lists/alice/json/json", listRef{user: "alice", slug: "json"}, true},
		{"https://mdblist.com/lists/alice/external/77", listRef{}, false},
		{"https://mdblist.com/lists/user/alice", listRef{}, false},
		{"https://mdblist.com/lists/alice", listRef{}, false},
		{"https://mdblist.com/lists/+42", listRef{}, false},
		{"https://mdblist.com/lists/0", listRef{}, false},
		{"https://mdblist.com/lists/alice//weekend", listRef{}, false},
		{"https://mdblist.com/lists/../user", listRef{}, false},
		{"https://mdblist.com/lists", listRef{}, false},
		{"https://mdblist.com/watchlist/alice", listRef{}, false},
		{"https://api.mdblist.com/lists/alice/weekend", listRef{}, false},
		{"https://mdblist.com.example/lists/alice/weekend", listRef{}, false},
		{"https://mdblist.com:8443/lists/alice/weekend", listRef{}, false},
		{"https://user:pass@mdblist.com/lists/alice/weekend", listRef{}, false},
		{"ftp://mdblist.com/lists/alice/weekend", listRef{}, false},
		{"mdblist.com/lists/alice/weekend", listRef{}, false},
		{"", listRef{}, false},
	}
	for _, tc := range cases {
		got, ok := parseListURL(tc.raw)
		if ok != tc.ok || got != tc.want {
			t.Errorf("parseListURL(%q) = %+v, %t; want %+v, %t", tc.raw, got, ok, tc.want, tc.ok)
		}
	}
}

// itemsTraversal is every page of one ListCustomListItems traversal.
type itemsTraversal struct {
	items []*pluginv1.WatchSyncCustomListItem
	pages int
	fault *pluginv1.WatchSyncFault
}

func listItemsAll(t *testing.T, s *Server, listURL string, maxItems int32) itemsTraversal {
	t.Helper()
	var result itemsTraversal
	token := ""
	for {
		response, err := s.ListCustomListItems(context.Background(), &pluginv1.WatchSyncCustomListServiceListCustomListItemsRequest{
			Context: authContext(testKey), ListUrl: listURL, PageToken: token, MaxItems: maxItems,
		})
		if err != nil {
			t.Fatalf("ListCustomListItems: %v", err)
		}
		result.pages++
		if response.GetFault() != nil {
			result.fault = response.GetFault()
			return result
		}
		result.items = append(result.items, response.GetItems()...)
		if token = response.GetNextPageToken(); token == "" {
			return result
		}
		if result.pages > 20 {
			t.Fatal("traversal did not end")
		}
	}
}

// itemKeys describes items as "type:tmdb:rank" for comparison.
func itemKeys(items []*pluginv1.WatchSyncCustomListItem) string {
	keys := make([]string, 0, len(items))
	for _, item := range items {
		kind := "movie"
		if item.GetMedia().GetMediaType() == mediaSeries {
			kind = "show"
		}
		keys = append(keys, kind+":"+item.GetMedia().GetExternalIds()["tmdb"]+":"+strconv.Itoa(int(item.GetRank())))
	}
	return strings.Join(keys, " ")
}

// twinListsUpstream answers the lookup of alice/weekend with twins 21 and 22
// and each list's pages from pages, keyed by "id?cursor".
func twinListsUpstream(t *testing.T, log *requestLog, pages map[string]string) *Server {
	t.Helper()
	return newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		log.record(r)
		if r.URL.Path == "/lists/alice/weekend" {
			writeJSON(w, `[
				{"id":21,"user_name":"alice","name":"Weekend","slug":"weekend","mediatype":"movie"},
				{"id":22,"user_name":"alice","name":"Weekend","slug":"weekend","mediatype":"show"}
			]`)
			return
		}
		id, ok := strings.CutSuffix(strings.TrimPrefix(r.URL.Path, "/lists/"), "/items")
		page, found := pages[id+"?"+r.URL.Query().Get("cursor")]
		if !ok || !found {
			t.Errorf("unexpected request %s?%s", r.URL.Path, r.URL.RawQuery)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		writeJSON(w, page)
	})
}

func movieItem(tmdb string, rank int) string {
	return `{"id":` + tmdb + `,"rank":` + strconv.Itoa(rank) + `,"title":"Movie ` + tmdb + `","mediatype":"movie","release_year":2024,"imdb_id":"tt` + tmdb + `"}`
}

func showItem(tmdb string, rank int) string {
	return `{"id":` + tmdb + `,"rank":` + strconv.Itoa(rank) + `,"title":"Show ` + tmdb + `","mediatype":"show","release_year":2019,"tvdb_id":9` + tmdb + `}`
}

func TestListCustomListItemsReadsTwinsOnePagePerCall(t *testing.T) {
	var log requestLog
	s := twinListsUpstream(t, &log, map[string]string{
		"21?":   `{"movies":[` + movieItem("101", 1) + `,` + movieItem("102", 2) + `],"shows":[],"pagination":{"next_cursor":"c2"}}`,
		"21?c2": `{"movies":[` + movieItem("103", 3) + `],"shows":[],"pagination":{"has_more":false}}`,
		"22?": `{"movies":[],"shows":[` + showItem("201", 1) +
			`,{"rank":2,"title":"No IDs","mediatype":"show"}],"pagination":{"has_more":false}}`,
	})
	result := listItemsAll(t, s, "https://mdblist.com/lists/alice/weekend/json", 0)
	if result.fault != nil || result.pages != 3 {
		t.Fatalf("traversal = %+v, want three pages", result)
	}
	if got, want := itemKeys(result.items), "movie:101:1 movie:102:2 movie:103:3 show:201:1"; got != want {
		t.Fatalf("items = %s, want %s", got, want)
	}
	movie := result.items[0].GetMedia()
	if movie.GetTitle() != "Movie 101" || movie.GetYear() != 2024 || movie.GetExternalIds()["imdb"] != "tt101" {
		t.Fatalf("movie = %v", movie)
	}
	show := result.items[3].GetMedia()
	if show.GetTitle() != "Show 201" || show.GetYear() != 2019 || show.GetExternalIds()["tvdb"] != "9201" {
		t.Fatalf("show = %v", show)
	}
	// The token carries the twins' IDs, so only the first call looks them up.
	log.assert(t,
		"/lists/alice/weekend",
		"/lists/21/items?limit=1000",
		"/lists/21/items?cursor=c2&limit=1000",
		"/lists/22/items?limit=1000",
	)
}

// Each twin stops once max_items of its items were read, in pages no larger
// than max_items.
func TestListCustomListItemsStopsEachListAtMaxItems(t *testing.T) {
	var log requestLog
	s := twinListsUpstream(t, &log, map[string]string{
		"21?":   `{"movies":[` + movieItem("101", 1) + `,` + movieItem("102", 2) + `],"pagination":{"next_cursor":"c2"}}`,
		"21?c2": `{"movies":[` + movieItem("103", 3) + `],"pagination":{"next_cursor":"c3"}}`,
		"22?":   `{"shows":[` + showItem("201", 1) + `],"pagination":{"has_more":false}}`,
	})
	result := listItemsAll(t, s, "https://mdblist.com/lists/alice/weekend", 3)
	if result.fault != nil {
		t.Fatalf("fault = %v", result.fault)
	}
	if got, want := itemKeys(result.items), "movie:101:1 movie:102:2 movie:103:3 show:201:1"; got != want {
		t.Fatalf("items = %s, want %s", got, want)
	}
	log.assert(t,
		"/lists/alice/weekend",
		"/lists/21/items?limit=3",
		"/lists/21/items?cursor=c2&limit=3",
		"/lists/22/items?limit=3",
	)
}

func TestListCustomListItemsByIDSkipsTheLookup(t *testing.T) {
	var log requestLog
	s := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		log.record(r)
		writeJSON(w, `{"movies":[`+movieItem("101", 1)+`],"pagination":{"has_more":false}}`)
	})
	result := listItemsAll(t, s, "https://mdblist.com/lists/4242/json", 0)
	if result.fault != nil || itemKeys(result.items) != "movie:101:1" {
		t.Fatalf("traversal = %+v", result)
	}
	log.assert(t, "/lists/4242/items?limit=1000")
}

func TestListCustomListItemsFaults(t *testing.T) {
	type answer struct {
		status int
		body   string
	}
	resolved := answer{body: `[{"id":21,"user_name":"alice","slug":"weekend","mediatype":"movie"}]`}
	cases := []struct {
		name       string
		listURL    string
		pageToken  string
		resolve    answer
		items      answer
		retryAfter string
		want       pluginv1.WatchSyncFaultCode
		message    string
	}{
		{name: "rejected key", resolve: answer{status: http.StatusUnauthorized}, want: pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_INVALID_CREDENTIAL},
		{name: "forbidden list", resolve: answer{status: http.StatusForbidden}, want: pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_PERMISSION_DENIED, message: listDeniedMessage + " (HTTP 403)"},
		{name: "missing list", resolve: answer{status: http.StatusNotFound}, want: pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_PERMISSION_DENIED, message: listDeniedMessage + " (HTTP 404)"},
		{name: "rate limited", resolve: answer{status: http.StatusTooManyRequests}, retryAfter: "3600", want: pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_RATE_LIMITED},
		{name: "error object", resolve: answer{body: `{"error":"List is private to alice"}`}, want: pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_PERMISSION_DENIED, message: listDeniedMessage},
		{name: "no list", resolve: answer{body: `[]`}, want: pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_PERMISSION_DENIED, message: listMissingMessage},
		{name: "forbidden items", resolve: resolved, items: answer{status: http.StatusForbidden}, want: pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_PERMISSION_DENIED},
		{name: "items error object", resolve: resolved, items: answer{body: `{"error":"Permission denied"}`}, want: pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_PERMISSION_DENIED, message: listDeniedMessage},
		{name: "external list", listURL: "https://mdblist.com/lists/alice/external/77", want: pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_INVALID_REQUEST, message: invalidListURLMessage},
		{name: "foreign page token", pageToken: encodePageToken(pageToken{Kind: tokenKindWatchlist, Cursor: "c2"}), want: pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_INVALID_REQUEST, message: invalidPageTokenMessage},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
				reply := tc.items
				if r.URL.Path == "/lists/alice/weekend" {
					reply = tc.resolve
				} else if r.URL.Path != "/lists/21/items" {
					t.Errorf("unexpected request %s", r.URL.Path)
				}
				if tc.retryAfter != "" {
					w.Header().Set("Retry-After", tc.retryAfter)
				}
				if reply.status != 0 {
					w.WriteHeader(reply.status)
				}
				writeJSON(w, reply.body)
			})
			listURL := tc.listURL
			if listURL == "" {
				listURL = "https://mdblist.com/lists/alice/weekend"
			}
			response, err := s.ListCustomListItems(context.Background(), &pluginv1.WatchSyncCustomListServiceListCustomListItemsRequest{
				Context: authContext(testKey), ListUrl: listURL, PageToken: tc.pageToken,
			})
			if err != nil {
				t.Fatalf("ListCustomListItems: %v", err)
			}
			fault := response.GetFault()
			if fault.GetCode() != tc.want || len(response.GetItems()) != 0 || response.GetNextPageToken() != "" {
				t.Fatalf("response = %v, want only a %v fault", response, tc.want)
			}
			if tc.message != "" && fault.GetSafeMessage() != tc.message {
				t.Fatalf("safe message = %q, want %q", fault.GetSafeMessage(), tc.message)
			}
			if strings.Contains(fault.GetSafeMessage(), testKey) {
				t.Fatalf("safe message %q holds the API key", fault.GetSafeMessage())
			}
			if tc.retryAfter != "" && fault.GetRetryAfter().AsDuration() != time.Hour {
				t.Fatalf("retry after = %v, want 1h", fault.GetRetryAfter().AsDuration())
			}
		})
	}
}
