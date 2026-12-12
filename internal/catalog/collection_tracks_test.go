package catalog

import (
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"sync/atomic"
	"testing"
)

func TestDownloadCollectionFollowsOnlyTrackCursors(t *testing.T) {
	client := fixtureClient(t, func(w http.ResponseWriter, r *http.Request) {
		var body object
		_ = json.NewDecoder(r.Body).Decode(&body)
		switch {
		case textAt(body, "browseId") == "VLsynthetic":
			response := playlistPaginationResponse()
			section := at(response, "contents", "twoColumnBrowseResultsRenderer", "secondaryContents", "sectionListRenderer").(object)
			section["contents"] = append(arrayAt(section, "contents"), object{"musicShelfRenderer": object{"contents": []any{responsiveSong("rec123ABC_-", "Recommended song")}}})
			_ = json.NewEncoder(w).Encode(response)
		case textAt(body, "continuation") == "synthetic-tracks-2":
			_ = json.NewEncoder(w).Encode(object{"onResponseReceivedActions": []any{object{"appendContinuationItemsAction": object{"continuationItems": []any{responsiveSong("def456ABC_-", "Final track")}}}}})
		default:
			t.Error("collection downloader requested the recommendations cursor")
			w.WriteHeader(http.StatusBadRequest)
		}
	})
	rows, err := client.CollectionTracks(t.Context(), "VLsynthetic", "")
	if err != nil || len(rows) != 2 || rows[0].Title != "First" || rows[1].Title != "Final track" {
		t.Fatal("collection did not contain exactly its own tracks", err)
	}
}

func TestBrowseCollectionSeparatesTrackAndRecommendationStreams(t *testing.T) {
	for _, id := range []string{"VLordinary", "MPRE_album"} {
		t.Run(id, func(t *testing.T) {
			var recommendations atomic.Int32
			client := fixtureClient(t, func(w http.ResponseWriter, req *http.Request) {
				var body object
				_ = json.NewDecoder(req.Body).Decode(&body)
				token := textAt(body, "continuation")
				if token == "" {
					token = req.URL.Query().Get("continuation")
				}
				var response object
				switch token {
				case "":
					response = playlistPaginationResponse()
					section := at(response, "contents", "twoColumnBrowseResultsRenderer", "secondaryContents", "sectionListRenderer").(object)
					if id == "MPRE_album" {
						response["header"] = albumMetadataResponse()["header"]
						shelf := section["contents"].([]any)[0].(object)
						shelf["musicShelfRenderer"] = shelf["musicPlaylistShelfRenderer"]
						delete(shelf, "musicPlaylistShelfRenderer")
					}
					// An untitled inline recommendation must stay separate too.
					section["contents"] = append(arrayAt(section, "contents"), object{
						"musicShelfRenderer": object{"contents": []any{responsiveSong("rec001ABC_-", "Inline")}},
					})
				case "synthetic-tracks-2":
					response = object{"onResponseReceivedActions": []any{object{"appendContinuationItemsAction": object{
						"continuationItems": []any{bareAlbumMetadataSong("trk002ABC_-", "Second"), playlistContinuationItem("last-track")},
					}}}}
				case "last-track":
					response = object{"continuationContents": object{"musicShelfContinuation": object{
						"contents": []any{bareAlbumMetadataSong("trk003ABC_-", "Third")},
					}}}
				case "synthetic-recommendations":
					recommendations.Add(1)
					response = object{"continuationContents": object{"musicShelfContinuation": object{
						"contents": []any{bareAlbumMetadataSong("rec002ABC_-", "Recommended")},
					}}}
				default:
					t.Error("unexpected collection cursor")
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				_ = json.NewEncoder(w).Encode(response)
			})
			page, err := client.BrowseWithParams(t.Context(), id, "sort%3D")
			if err != nil || len(page.Shelves) != 2 || page.Shelves[0].PlaylistSection != PlaylistSectionTracks ||
				page.Shelves[1].PlaylistSection != PlaylistSectionExtras || page.ContinuationSection != PlaylistSectionTracks {
				t.Fatalf("bad first page: %+v, %v", page, err)
			}
			var tracks []Item
			for i, want := range []string{"First", "Second", "Third"} {
				if i != 0 {
					page, err = client.Continue(t.Context(), page.Continuation)
				}
				got := page.CollectionTracks()
				if err != nil || len(got) != 1 || got[0].Title != want || page.HasMoreTracks() != (i < 2) {
					t.Fatalf("wrong collection page %d: %+v, %v", i, page, err)
				}
				if i > 0 && id == "MPRE_album" && got[0].Album != "Parent album" {
					t.Fatal("bare continuation lost the album's metadata")
				}
				tracks = append(tracks, got...)
			}
			if page.Continuation == "" || page.ContinuationSection != PlaylistSectionExtras {
				t.Fatal("track exhaustion did not expose the outer cursor")
			}
			extras, err := client.Continue(t.Context(), page.Continuation)
			if err != nil || len(extras.CollectionTracks()) != 0 || len(extras.Items) != 1 || extras.Items[0].Album != "" ||
				extras.Shelves[0].PlaylistSection != PlaylistSectionExtras || extras.Continuation != "" {
				t.Fatalf("recommendation inherited track membership or metadata: %+v, %v", extras, err)
			}
			download, err := client.CollectionTracks(t.Context(), id, "sort%3D")
			if err != nil || !slices.Equal(download, tracks) || recommendations.Load() != 1 {
				t.Fatalf("download diverged from collection tracks: %+v, %v", download, err)
			}
		})
	}
}

func TestDownloadCollectionRejectsRepeatedTrackCursor(t *testing.T) {
	var calls atomic.Int32
	client := fixtureClient(t, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) > 2 {
			t.Error("repeated upstream cursor was followed")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(playlistPaginationResponse())
	})
	tracks, err := client.CollectionTracks(t.Context(), "VLordinary", "")
	if !errors.Is(err, ErrStalledContinuation) || len(tracks) != 0 {
		t.Fatalf("partial collection reported as complete: %+v, %v", tracks, err)
	}
}

func TestBrowseCollectionPrefersExplicitPlaylistAfterUntitledRecommendation(t *testing.T) {
	client := fixtureClient(t, func(w http.ResponseWriter, r *http.Request) {
		response := playlistPaginationResponse()
		section := at(response, "contents", "twoColumnBrowseResultsRenderer", "secondaryContents", "sectionListRenderer").(object)
		related := object{"musicShelfRenderer": object{"contents": []any{responsiveSong("rec001ABC_-", "Related")}}}
		section["contents"] = append([]any{related}, arrayAt(section, "contents")...)
		_ = json.NewEncoder(w).Encode(response)
	})
	page, err := client.Browse(t.Context(), "VLordinary")
	if err != nil || len(page.Shelves) != 2 || page.Shelves[0].PlaylistSection != PlaylistSectionExtras ||
		page.Shelves[1].PlaylistSection != PlaylistSectionTracks || !slices.Equal(page.CollectionTracks(), page.Shelves[1].Items) {
		t.Fatalf("leading recommendation became part of the playlist: %+v, %v", page, err)
	}
}
