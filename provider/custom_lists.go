package provider

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	pluginv1 "github.com/prairie-server/prairie-plugin-sdk/pkg/pluginproto/prairie/plugin/v1"
)

// Prairie collections can follow an MDBList list. These RPCs read the account's
// lists, private ones included, through the profile's API key, so Prairie needs
// no key of its own to read a private list.

const (
	listWebBase = "https://mdblist.com/lists/"

	invalidListURLMessage = "The address is not an MDBList list this plugin can read"
	listMissingMessage    = "MDBList returned no list at this address, or this account can't read it"
	listDeniedMessage     = "MDBList won't show this list to this account; it may be private or deleted"
)

// ListCustomLists returns the account's own lists and the lists it liked,
// each once. Twin lists, a movie list and a show list that share one
// address, become one entry.
func (s *Server) ListCustomLists(ctx context.Context, req *pluginv1.WatchSyncCustomListServiceListCustomListsRequest) (*pluginv1.WatchSyncCustomListServiceListCustomListsResponse, error) {
	client, fault := s.authenticatedClient(req.GetContext())
	if fault != nil {
		return &pluginv1.WatchSyncCustomListServiceListCustomListsResponse{Fault: fault}, nil
	}
	lists, fault := client.customLists(ctx)
	return &pluginv1.WatchSyncCustomListServiceListCustomListsResponse{Lists: lists, Fault: fault}, nil
}

func (c *apiClient) customLists(ctx context.Context) ([]*pluginv1.WatchSyncCustomList, *pluginv1.WatchSyncFault) {
	var own []mdblistUserList
	if err := c.get(ctx, "/lists/user", nil, &own); err != nil {
		return nil, faultFor(err)
	}
	liked, err := c.likedLists(ctx)
	if err != nil {
		if !likedListsUnavailable(err) {
			return nil, faultFor(err)
		}
		liked = nil
	}
	// MDBList leaves user_name empty on some of the account's own lists. The
	// account's username fills it, read only when a list needs it.
	username := ""
	if slices.ContainsFunc(own, func(list mdblistUserList) bool { return strings.TrimSpace(list.UserName) == "" }) {
		var user mdblistUser
		if err := c.get(ctx, "/user", nil, &user); err != nil {
			return nil, faultFor(err)
		}
		username = strings.TrimSpace(user.Username)
	}
	set := newCustomListSet()
	for _, list := range own {
		set.add(list, username, true)
	}
	for _, list := range liked {
		set.add(list, "", false)
	}
	return set.lists, nil
}

// likedListsPageSize and maxLikedListPages bound the liked-list read.
const (
	likedListsPageSize = 100
	maxLikedListPages  = 50
)

// likedLists reads every page of the lists the account liked. MDBList
// serves them at /lists/liked as {"lists": [...], "pagination": {...}},
// paged with limit and offset; /lists/user/liked would be the lists of a
// user named "liked".
func (c *apiClient) likedLists(ctx context.Context) ([]mdblistUserList, error) {
	var liked []mdblistUserList
	for page := 0; page < maxLikedListPages; page++ {
		var answer struct {
			Lists      []mdblistUserList `json:"lists"`
			Pagination *struct {
				HasMore bool `json:"has_more"`
			} `json:"pagination"`
		}
		query := url.Values{"limit": {strconv.Itoa(likedListsPageSize)}, "offset": {strconv.Itoa(len(liked))}}
		if err := c.get(ctx, "/lists/liked", query, &answer); err != nil {
			return nil, err
		}
		liked = append(liked, answer.Lists...)
		if len(answer.Lists) == 0 || answer.Pagination == nil || !answer.Pagination.HasMore {
			break
		}
	}
	return liked, nil
}

// likedListsUnavailable reports whether a liked-lists read failed in a way
// that leaves the account's own lists worth returning. MDBList does not
// document /lists/liked, so a refusal or an unexpected shape there
// means no liked lists rather than a failed call. The own-lists read just
// accepted the key, and a rate limit or outage still fails the call.
func likedListsUnavailable(err error) bool {
	var status *statusError
	var decode *decodeError
	return errors.As(err, &decode) ||
		errors.As(err, &status) && (status.status == http.StatusForbidden || status.status == http.StatusNotFound)
}

// customListSet collects lists in the order they arrive, one entry per
// address. A list ID seen before, such as a liked list the account also
// owns, is skipped.
type customListSet struct {
	lists []*pluginv1.WatchSyncCustomList
	byURL map[string]*pluginv1.WatchSyncCustomList
	seen  map[int]bool
}

func newCustomListSet() *customListSet {
	return &customListSet{byURL: map[string]*pluginv1.WatchSyncCustomList{}, seen: map[int]bool{}}
}

// add records one MDBList list. owner names the account for its own lists
// whose user_name is empty. A list without an address Prairie can store, and an
// external list, which MDBList reads from another site, are skipped.
func (s *customListSet) add(list mdblistUserList, owner string, owned bool) {
	if list.ID <= 0 || s.seen[list.ID] || strings.EqualFold(strings.TrimSpace(list.Type), "external") {
		return
	}
	s.seen[list.ID] = true
	address := listWebURL(firstNonEmpty(list.UserName, owner), list.Slug)
	if address == "" {
		return
	}
	entry := s.byURL[address]
	if entry == nil {
		entry = &pluginv1.WatchSyncCustomList{Url: address, Name: strings.TrimSpace(list.Name)}
		s.byURL[address] = entry
		s.lists = append(s.lists, entry)
	}
	for _, mediaType := range listMediaTypes(list.Mediatype) {
		if !slices.Contains(entry.MediaTypes, mediaType) {
			entry.MediaTypes = append(entry.MediaTypes, mediaType)
		}
	}
	slices.Sort(entry.MediaTypes)
	entry.ItemCount = int32(min(int64(entry.ItemCount)+int64(max(list.Items, 0)), math.MaxInt32))
	entry.Private = entry.Private || list.Private
	entry.Dynamic = entry.Dynamic || list.Dynamic || strings.EqualFold(strings.TrimSpace(list.Type), "dynamic")
	entry.Owned = entry.Owned || owned
}

// listWebURL is the list's page on mdblist.com, or "" without a user or slug.
func listWebURL(user, slug string) string {
	user, slug = strings.TrimSpace(user), strings.TrimSpace(slug)
	if user == "" || slug == "" {
		return ""
	}
	return listWebBase + url.PathEscape(user) + "/" + url.PathEscape(slug)
}

// listMediaTypes maps a list's mediatype. A list without one holds both.
func listMediaTypes(mediatype string) []pluginv1.WatchSyncMediaType {
	switch strings.ToLower(strings.TrimSpace(mediatype)) {
	case "movie":
		return []pluginv1.WatchSyncMediaType{pluginv1.WatchSyncMediaType_WATCH_SYNC_MEDIA_TYPE_MOVIE}
	case "show":
		return []pluginv1.WatchSyncMediaType{pluginv1.WatchSyncMediaType_WATCH_SYNC_MEDIA_TYPE_SERIES}
	default:
		return []pluginv1.WatchSyncMediaType{
			pluginv1.WatchSyncMediaType_WATCH_SYNC_MEDIA_TYPE_MOVIE,
			pluginv1.WatchSyncMediaType_WATCH_SYNC_MEDIA_TYPE_SERIES,
		}
	}
}

// ListCustomListItems returns one MDBList page of the list at list_url. An
// address can stand for twin lists; their pages follow one another, and each
// item keeps its rank in its own list for Prairie to sort by.
func (s *Server) ListCustomListItems(ctx context.Context, req *pluginv1.WatchSyncCustomListServiceListCustomListItemsRequest) (*pluginv1.WatchSyncCustomListServiceListCustomListItemsResponse, error) {
	client, fault := s.authenticatedClient(req.GetContext())
	if fault != nil {
		return itemsFault(fault), nil
	}
	if req.GetMaxItems() < 0 {
		return itemsFault(invalidRequestFault("max_items must not be negative")), nil
	}
	ref, ok := parseListURL(req.GetListUrl())
	if !ok {
		return itemsFault(invalidRequestFault(invalidListURLMessage)), nil
	}
	token, fault := decodePageToken(req.GetPageToken(), tokenKindCustomList)
	if fault != nil {
		return itemsFault(fault), nil
	}
	if len(token.Lists) == 0 {
		ids, fault := client.resolveList(ctx, ref)
		if fault != nil {
			return itemsFault(fault), nil
		}
		token.Lists = ids
	}
	return client.customListPage(ctx, token, int(req.GetMaxItems())), nil
}

func itemsFault(fault *pluginv1.WatchSyncFault) *pluginv1.WatchSyncCustomListServiceListCustomListItemsResponse {
	return &pluginv1.WatchSyncCustomListServiceListCustomListItemsResponse{Fault: fault}
}

// isListID reports whether segment is a list ID: a positive decimal number.
func isListID(segment string) bool {
	id, err := strconv.Atoi(segment)
	return err == nil && id > 0 && strings.Trim(segment, "0123456789") == ""
}

// listRef is a list address: a user and slug, or a list ID.
type listRef struct {
	user, slug string
	id         int
}

// parseListURL reads a list address on mdblist.com: /lists/{user}/{slug} or
// /lists/{id}, optionally followed by MDBList's /json feed suffix, a query, or
// a fragment. Every other address, such as /lists/{user}/external/{id}, is
// not a list this plugin reads.
func parseListURL(raw string) (listRef, bool) {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.User != nil || parsed.Port() != "" ||
		(parsed.Scheme != "http" && parsed.Scheme != "https") {
		return listRef{}, false
	}
	if host := strings.ToLower(parsed.Hostname()); host != "mdblist.com" && host != "www.mdblist.com" {
		return listRef{}, false
	}
	rest, ok := strings.CutPrefix(strings.TrimRight(parsed.Path, "/"), "/lists/")
	if !ok {
		return listRef{}, false
	}
	segments := strings.Split(rest, "/")
	// A trailing "json" is the feed suffix only after a whole list address,
	// so a list whose slug is "json" keeps it.
	if n := len(segments); n == 3 || n == 2 && isListID(segments[0]) {
		if segments[n-1] == "json" {
			segments = segments[:n-1]
		}
	}
	for _, segment := range segments {
		if segment == "" || segment == "." || segment == ".." {
			return listRef{}, false
		}
	}
	switch len(segments) {
	case 1:
		if !isListID(segments[0]) {
			return listRef{}, false
		}
		id, _ := strconv.Atoi(segments[0])
		return listRef{id: id}, true
	case 2:
		// MDBList's API serves a user's list of lists at /lists/user/{name},
		// so no list can be read by name under the user "user".
		if segments[0] == "user" {
			return listRef{}, false
		}
		return listRef{user: segments[0], slug: segments[1]}, true
	default:
		return listRef{}, false
	}
}

// resolveList returns the IDs of the lists at ref. A list ID needs no lookup;
// a name can stand for two twin lists.
func (c *apiClient) resolveList(ctx context.Context, ref listRef) ([]int, *pluginv1.WatchSyncFault) {
	if ref.id > 0 {
		return []int{ref.id}, nil
	}
	var lookup mdblistListLookup
	if err := c.get(ctx, "/lists/"+url.PathEscape(ref.user)+"/"+url.PathEscape(ref.slug), nil, &lookup); err != nil {
		return nil, listReadFault(err)
	}
	if lookup.refused {
		return nil, permissionDeniedFault(listDeniedMessage)
	}
	var ids []int
	for _, list := range lookup.lists {
		if list.ID > 0 && !slices.Contains(ids, list.ID) {
			ids = append(ids, list.ID)
		}
	}
	if len(ids) == 0 {
		return nil, permissionDeniedFault(listMissingMessage)
	}
	return ids, nil
}

// customListPage reads the next page of the list at token.Index. A list ends
// at its last page, or once maxItems of its items were read when maxItems is
// set; the token then moves to the next twin.
func (c *apiClient) customListPage(ctx context.Context, token pageToken, maxItems int) *pluginv1.WatchSyncCustomListServiceListCustomListItemsResponse {
	state := token.state()
	var extra url.Values
	if maxItems > 0 {
		// Pages no larger than Prairie will use, so a short collection costs one
		// small page per list. The size stays the same on every page of a
		// list, because MDBList does not say whether a cursor holds it.
		extra = url.Values{"limit": {strconv.Itoa(min(maxItems, syncPageLimit))}}
	}
	path := "/lists/" + strconv.Itoa(token.Lists[token.Index]) + "/items"
	payload, done, fault := readTitlePage(ctx, c, path, &state, extra, listReadFault)
	if fault != nil {
		return itemsFault(fault)
	}
	if !emptyJSONValue(payload.Error) {
		return itemsFault(permissionDeniedFault(listDeniedMessage))
	}
	response := &pluginv1.WatchSyncCustomListServiceListCustomListItemsResponse{Items: customListItems(payload, token.Read)}
	token.Read += len(payload.Movies) + len(payload.Shows)
	if done || (maxItems > 0 && token.Read >= maxItems) {
		if token.Index+1 >= len(token.Lists) {
			return response
		}
		token.Index++
		token.Read = 0
		state = pageState{}
	}
	token.setState(state)
	response.NextPageToken = encodePageToken(token)
	return response
}

// customListItems maps one page. read is how many items of the list came
// before it, which numbers an item MDBList sent without a rank. An item
// without an IMDb, TMDB, or TVDB ID cannot match a Prairie title and is left out.
func customListItems(payload mdblistWatchlistResponse, read int) []*pluginv1.WatchSyncCustomListItem {
	items := make([]*pluginv1.WatchSyncCustomListItem, 0, len(payload.Movies)+len(payload.Shows))
	add := func(mediaType pluginv1.WatchSyncMediaType, item mdblistWatchlistItem, position int) {
		media := titleMedia(mediaType, item.Title, item.ReleaseYear, item.preferredIDs())
		if len(media.GetExternalIds()) == 0 {
			return
		}
		rank := item.Rank
		if rank <= 0 {
			rank = position
		}
		items = append(items, &pluginv1.WatchSyncCustomListItem{Media: media, Rank: int32(min(rank, math.MaxInt32))})
	}
	for index, item := range payload.Movies {
		add(pluginv1.WatchSyncMediaType_WATCH_SYNC_MEDIA_TYPE_MOVIE, item, read+index+1)
	}
	for index, item := range payload.Shows {
		add(pluginv1.WatchSyncMediaType_WATCH_SYNC_MEDIA_TYPE_SERIES, item, read+len(payload.Movies)+index+1)
	}
	return items
}

// listReadFault maps an error from reading a list Prairie named. MDBList answers
// a rejected key with 401, so here a 403 or 404 means the account cannot read
// that list, not that the key is bad. MDBList's error text is not quoted.
func listReadFault(err error) *pluginv1.WatchSyncFault {
	var status *statusError
	if errors.As(err, &status) {
		switch status.status {
		case http.StatusUnauthorized:
			return invalidCredentialFault("MDBList rejected the API key")
		case http.StatusForbidden, http.StatusNotFound:
			return permissionDeniedFault(fmt.Sprintf("%s (HTTP %d)", listDeniedMessage, status.status))
		}
	}
	return faultFor(err)
}
