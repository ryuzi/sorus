package server

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestGallerySortByTakenAt(t *testing.T) {
	t.Parallel()
	env := galleryEnv(t, map[string]string{
		"latest": ":::gallery tag=\"album\" sort=\"latest\"\n:::\n",
		"oldest": ":::gallery tag=\"album\" sort=\"oldest\"\n:::\n",
	}, "")
	var ids, alts []string
	for i, photo := range []struct {
		created string
		taken   any
	}{
		{"2025-01-01 10:00:00", "2018-01-01 10:00:00"},
		{"2025-01-01 10:00:00", "2023-01-01 10:00:00"},
		{"2024-01-01 10:00:00", "2023-01-01 10:00:00"},
		{"2020-01-01 10:00:00", nil},
	} {
		id, alt := fmt.Sprintf("%032x", i+1), fmt.Sprintf("写真%03d", i)
		env.insertMedia(id, id+".webp", alt, "", "album")
		if _, err := env.db.Exec(`UPDATE media SET created_at = ?, taken_at = ? WHERE id = ?`, photo.created, photo.taken, id); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(env.uploadDir, id+"-original.webp"), nil, 0600); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
		alts = append(alts, alt)
	}

	c := env.newClient()
	latest := []string{alts[2], alts[1], alts[3], alts[0]}
	oldest := slices.Clone(latest)
	slices.Reverse(oldest)
	for _, tc := range []struct {
		sort string
		want []string
	}{{"latest", latest}, {"oldest", oldest}} {
		t.Run(tc.sort, func(t *testing.T) {
			res := c.get("/articles/" + tc.sort)
			expectStatus(t, res, http.StatusOK)
			if got := galleryAlts(res.Body); !slices.Equal(got, tc.want) {
				t.Errorf("article order = %v, want %v", got, tc.want)
			}
			page := getGalleryAPI(t, c, "tag=album&sort="+tc.sort+"&limit=2&offset=1")
			if got, want := galleryAlts(page.HTML), tc.want[1:3]; !slices.Equal(got, want) {
				t.Errorf("API page order = %v, want %v", got, want)
			}
		})
	}

	t.Run("remote", func(t *testing.T) {
		tags := []string{"album"}
		want := []string{ids[2], ids[1], ids[3], ids[0]}
		tagIDs, err := env.server.remoteTagMediaIDs(t.Context(), tags)
		if err != nil {
			t.Fatal(err)
		}
		if got := tagIDs["album"]; !slices.Equal(got, want) {
			t.Errorf("remoteTagMediaIDs order = %v, want %v", got, want)
		}
		records, _, err := env.server.remoteMediaFor(t.Context(), tags, maxRemoteMediaItems)
		if err != nil {
			t.Fatal(err)
		}
		var recordIDs []string
		for _, record := range records {
			recordIDs = append(recordIDs, record.ID)
		}
		if !slices.Equal(recordIDs, want) {
			t.Errorf("remoteMediaFor order = %v, want %v", recordIDs, want)
		}
	})
}
