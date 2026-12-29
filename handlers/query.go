package handlers

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"

	"github.com/fernandoamerico/dimy/db"
)

var fieldName = regexp.MustCompile(`^[A-Za-z0-9_]{1,64}$`)

// jsonField is the SQL expression for a document field as text.
// name must be a constant or have matched fieldName: it is inlined.
func jsonField(name string) string {
	if db.Postgres {
		return fmt.Sprintf("(data::jsonb)->>'%s'", name)
	}
	return fmt.Sprintf("CASE json_type(data, '$.%[1]s') WHEN 'true' THEN 'true' WHEN 'false' THEN 'false' ELSE CAST(json_extract(data, '$.%[1]s') AS TEXT) END", name)
}

// publishedOnly hides drafts. The panel stores the state as "_status"
// (publications) or "status" (pages); documents without one are published.
func publishedOnly() string {
	return fmt.Sprintf("COALESCE(%s, '') <> 'draft' AND COALESCE(%s, '') <> 'draft'", jsonField("status"), jsonField("_status"))
}

// canSeeDrafts is true for panel users and for keys that can manage content.
// Anonymous callers and read keys, which feed public sites, only see published.
func canSeeDrafts(role string) bool {
	return role != "" && role != "read"
}

// documentFilter turns the optional query parameters into WHERE and ORDER BY.
//
//	slug=x              matches the _slug or slug field
//	where.<field>=x     exact match on a field
//	sort=createdAt|updatedAt|publishDate|title and order=asc|desc
func documentFilter(q url.Values, collectionID, role string) (where, orderBy string, args []interface{}, err error) {
	args = []interface{}{collectionID}
	clauses := []string{"collection_id = $1"}
	param := func(v string) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}

	if !canSeeDrafts(role) {
		clauses = append(clauses, publishedOnly())
	}
	if slug := q.Get("slug"); slug != "" {
		a, b := param(slug), param(slug)
		clauses = append(clauses, fmt.Sprintf("(%s = %s OR %s = %s)", jsonField("_slug"), a, jsonField("slug"), b))
	}
	for key, values := range q {
		name, found := strings.CutPrefix(key, "where.")
		if !found {
			continue
		}
		if !fieldName.MatchString(name) {
			return "", "", nil, errors.New("nome de campo inválido")
		}
		clauses = append(clauses, fmt.Sprintf("%s = %s", jsonField(name), param(values[0])))
	}

	column, found := map[string]string{
		"":            "created_at",
		"createdAt":   "created_at",
		"updatedAt":   "updated_at",
		"publishDate": fmt.Sprintf("COALESCE(NULLIF(%s, ''), CAST(created_at AS TEXT))", jsonField("_publishDate")),
		"title":       fmt.Sprintf("LOWER(COALESCE(%s, %s, ''))", jsonField("_title"), jsonField("title")),
	}[q.Get("sort")]
	if !found {
		return "", "", nil, errors.New("sort inválido")
	}
	direction := "DESC"
	switch q.Get("order") {
	case "", "desc":
	case "asc":
		direction = "ASC"
	default:
		return "", "", nil, errors.New("order inválido")
	}

	return strings.Join(clauses, " AND "), column + " " + direction + ", id", args, nil
}
