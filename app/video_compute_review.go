package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sort"
	"strconv"
)

type matchVersion struct {
	size, modified, duration int64
	review                   string
}

func matchVersionKey(size, modified int64) string {
	return strconv.FormatInt(size, 10) + "-" + strconv.FormatInt(modified, 10)
}

type matchGroupLink struct {
	computeMatch
	File matchedFile `json:"file"`
}

type matchGroup struct {
	Reference matchedFile      `json:"reference"`
	Links     []matchGroupLink `json:"links"`
	Pending   int              `json:"pending"`
}

func (s *videoComputeStore) setReview(ctx context.Context, id, version, review string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var size, modified int64
	err := s.db.QueryRowContext(ctx, `SELECT size,mtime FROM compute_fingerprints WHERE file=?
		AND EXISTS (SELECT 1 FROM compute_matches WHERE a=? OR b=?)`, id, id, id).Scan(&size, &modified)
	if errors.Is(err, sql.ErrNoRows) {
		return errComputeConflict
	}
	if err != nil {
		return err
	}
	if version != matchVersionKey(size, modified) {
		return errComputeConflict
	}
	if _, _, err := matchedRecord(id, size, modified); err != nil {
		return err
	}
	if review == "pending" {
		_, err = s.db.ExecContext(ctx, "DELETE FROM compute_reviews WHERE file=?", id)
	} else {
		_, err = s.db.ExecContext(ctx, `INSERT INTO compute_reviews(file,size,mtime,review) VALUES (?,?,?,?)
			ON CONFLICT(file) DO UPDATE SET size=excluded.size,mtime=excluded.mtime,review=excluded.review`, id, size, modified, review)
	}
	return err
}

func (s *videoComputeStore) groupPage(ctx context.Context, review string, offset, limit int) ([]matchGroup, int, error) {
	links, versions, err := s.sameMatches(ctx)
	if err != nil {
		return nil, 0, err
	}
	if len(links) == 0 {
		return []matchGroup{}, 0, nil
	}
	files, err := reviewCatalog(ctx, versions)
	if err != nil {
		return nil, 0, err
	}
	groups := groupSameMatches(links, files)
	if review != "" {
		filtered := groups[:0]
		for _, group := range groups {
			if (review == "pending") == (group.Pending > 0) {
				filtered = append(filtered, group)
			}
		}
		groups = filtered
	}
	total := len(groups)
	return groups[min(offset, total):min(offset+limit, total)], total, nil
}

func (s *videoComputeStore) sameMatches(ctx context.Context) ([]computeMatch, map[string]matchVersion, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT m.a,m.b,m.kind,m.start_a,m.end_a,m.start_b,m.end_b,m.frames,
		a.size,a.mtime,a.duration_ms,coalesce(ra.review,'pending'),b.size,b.mtime,b.duration_ms,coalesce(rb.review,'pending')
		FROM compute_matches m
		JOIN compute_fingerprints a ON a.file=m.a JOIN compute_fingerprints b ON b.file=m.b
		LEFT JOIN compute_reviews ra ON ra.file=a.file AND ra.size=a.size AND ra.mtime=a.mtime
		LEFT JOIN compute_reviews rb ON rb.file=b.file AND rb.size=b.size AND rb.mtime=b.mtime
		WHERE m.kind='same' ORDER BY m.frames DESC,m.a,m.b`)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var links []computeMatch
	versions := make(map[string]matchVersion)
	for rows.Next() {
		var m computeMatch
		var a, b matchVersion
		if err := rows.Scan(&m.A, &m.B, &m.Kind, &m.StartA, &m.EndA, &m.StartB, &m.EndB, &m.Frames,
			&a.size, &a.modified, &a.duration, &a.review, &b.size, &b.modified, &b.duration, &b.review); err != nil {
			return nil, nil, err
		}
		links = append(links, m)
		versions[m.A], versions[m.B] = a, b
	}
	return links, versions, rows.Err()
}

func reviewCatalog(ctx context.Context, versions map[string]matchVersion) (map[string]matchedFile, error) {
	ids := make([]string, 0, len(versions))
	for id := range versions {
		ids = append(ids, id)
	}
	encoded, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	rows, err := DB.QueryContext(ctx, `SELECT f.uuid,f.name,f.full_path,f.size,f.modified_ns,coalesce(d.width,0),coalesce(d.height,0)
		FROM json_each(?) i CROSS JOIN files f ON f.uuid=i.value `+currentVideoDetailsJoin+` WHERE `+activeVideoCondition, string(encoded))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	files := make(map[string]matchedFile, len(versions))
	for rows.Next() {
		var file matchedFile
		var path string
		var modified int64
		if err := rows.Scan(&file.UUID, &file.Name, &path, &file.Size, &modified, &file.Width, &file.Height); err != nil {
			return nil, err
		}
		v := versions[file.UUID]
		if file.Size != v.size || modified != v.modified {
			// Older catalog rows can lack mtime even if the fingerprint is current.
			src, err := openVideoSource(file.UUID, path)
			if err != nil || !videoVersionMatches(v.size, v.modified, src) {
				continue
			}
			file.Size = v.size
		}
		file.Path, file.Duration, file.Review = toRelPath(path), v.duration, v.review
		file.Version = matchVersionKey(v.size, v.modified)
		files[file.UUID] = file
	}
	return files, rows.Err()
}

// Each group uses a reference with a direct match to each member. If an
// unassigned file only matches earlier groups, retain its best direct pair.
func groupSameMatches(links []computeMatch, files map[string]matchedFile) []matchGroup {
	adjacent := make(map[string][]matchGroupLink)
	for _, match := range links {
		a, okA := files[match.A]
		b, okB := files[match.B]
		if okA && okB {
			adjacent[match.A] = append(adjacent[match.A], matchGroupLink{computeMatch: match, File: b})
			adjacent[match.B] = append(adjacent[match.B], matchGroupLink{computeMatch: match, File: a})
		}
	}
	ids := make([]string, 0, len(adjacent))
	for id := range adjacent {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool {
		left, right := len(adjacent[ids[i]]), len(adjacent[ids[j]])
		if left != right {
			return left > right
		}
		return ids[i] < ids[j]
	})
	groups := []matchGroup{}
	assigned := make(map[string]bool, len(ids))
	for _, id := range ids {
		if assigned[id] {
			continue
		}
		group := matchGroup{Reference: files[id]}
		for _, link := range adjacent[id] {
			if !assigned[link.File.UUID] {
				group.Links = append(group.Links, link)
				assigned[link.File.UUID] = true
			}
		}
		if len(group.Links) == 0 {
			group.Links = adjacent[id][:1]
		}
		assigned[id] = true
		if group.Reference.Review == "pending" {
			group.Pending++
		}
		for _, link := range group.Links {
			if link.File.Review == "pending" {
				group.Pending++
			}
		}
		groups = append(groups, group)
	}
	return groups
}
