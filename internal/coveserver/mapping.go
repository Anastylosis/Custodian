package coveserver

import (
	"strconv"
	"strings"

	cove "github.com/Anastylosis/cove-go"
	stash "github.com/Anastylosis/stash-go"
)

// sceneFromVideo maps a video read by id (so with fingerprints) to a scene.
// Files[0] is the primary, as in Stash: the ledger relies on it.
func sceneFromVideo(v *cove.Video) stash.Scene {
	sc := stash.Scene{
		ID:        strconv.Itoa(v.ID),
		Title:     deref(v.Title),
		Code:      deref(v.Code),
		Date:      deref(v.Date),
		Details:   deref(v.Details),
		Director:  deref(v.Director),
		URLs:      v.URLs,
		Organized: v.Organized,
	}
	if v.StudioID != nil {
		sc.Studio = &stash.Studio{ID: strconv.Itoa(*v.StudioID), Name: deref(v.StudioName)}
	}
	for _, t := range v.Tags {
		sc.Tags = append(sc.Tags, stash.Tag{ID: strconv.Itoa(t.ID), Name: t.Name})
	}
	for _, p := range v.Performers {
		sc.Performers = append(sc.Performers, stash.Performer{ID: strconv.Itoa(p.ID), Name: p.Name, Disambiguation: deref(p.Disambiguation)})
	}
	for _, r := range v.RemoteIDs {
		sc.StashIDs = append(sc.StashIDs, stash.StashID{Endpoint: r.Endpoint, ID: r.RemoteID})
	}

	primary := v.PrimaryFile()
	if primary != nil {
		sc.Files = append(sc.Files, fileFromCove(*primary))
		for _, c := range primary.Captions {
			sc.Captions = append(sc.Captions, stash.Caption{LanguageCode: c.LanguageCode, CaptionType: c.CaptionType})
		}
	}
	for _, f := range v.Files {
		if primary != nil && f.ID == primary.ID {
			continue
		}
		sc.Files = append(sc.Files, fileFromCove(f))
	}
	return sc
}

func fileFromCove(f cove.VideoFile) stash.File {
	out := stash.File{
		ID:         strconv.Itoa(f.ID),
		Basename:   f.Basename,
		Path:       f.Path,
		Size:       f.Size,
		Format:     f.Format,
		Width:      f.Width,
		Height:     f.Height,
		Duration:   f.Duration,
		VideoCodec: f.VideoCodec,
		AudioCodec: f.AudioCodec,
		FrameRate:  f.FrameRate,
		BitRate:    f.BitRate,
	}
	for _, fp := range f.Fingerprints {
		// An empty value would read as "has a phash" to the ledger's gap.
		if fp.Value == "" {
			continue
		}
		val := fp.Value
		if fp.Type == "phash" || fp.Type == "md5" || fp.Type == "oshash" {
			val = strings.ToLower(val)
		}
		out.Fingerprints = append(out.Fingerprints, stash.Fingerprint{Type: fp.Type, Value: val})
	}
	return out
}

func deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}
