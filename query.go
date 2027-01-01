package maniflex

import (
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

var filterKeyRe = regexp.MustCompile(`^filter(?:\[(\d+)\])?$`)

const (
	defaultPage  = 1
	defaultLimit = 20
	// maxPage keeps the largest HTTP offset safe even on 32-bit platforms:
	// (maxPage-1)*maxLimit is below MaxInt32.
	maxPage  = 1_000_000
	maxLimit = 200
)

// SortDir is a sort direction.
type SortDir string

const (
	SortAsc  SortDir = "asc"
	SortDesc SortDir = "desc"
)

// SortExpr is a parsed sort instruction.
type SortExpr struct {
	DBName    string  // DB column name
	Direction SortDir // asc or desc

	// IsLocale is true when the sort column is a LocaleString field and the
	// sort should use a JSON path expression targeting LocaleKey.
	IsLocale  bool
	LocaleKey string // e.g. "ar" — set by locale enrichment in the Deserialize step

	// Nested sort — the sort name contained a "." referencing a BelongsTo
	// relation, e.g. ?sort=vendor.name:asc. Mirrors the nested fields on
	// FilterExpr; the query builder adds a LEFT JOIN and orders on the
	// related table's column.
	IsNested      bool
	RelationKey   string // relation key / JOIN alias, e.g. "vendor"
	RelationModel string // related model struct name, e.g. "Vendor"
	RelationTable string // DB table of related model, e.g. "vendors"
	RelationFK    string // FK column on THIS table, e.g. "vendor_id"
	NestedField   string // DB column on the related table, e.g. "name"
}

// MaxIncludeDepth is the number of dot-separated segments ?include= accepts:
// "author" is depth 1, "author.company" is depth 2, and "author.company.owner"
// is refused.
//
// Capped because the tree is client-supplied and each level multiplies work: the
// includes are batched per level, so a request costs one query per node, and an
// uncapped tree would let a caller pick that number. Two levels covers what
// nesting is actually for — reaching the thing your thing belongs to — without
// making the cost of a request a matter of opinion.
const MaxIncludeDepth = 2

// QueryParams holds all URL query parameters parsed for a list request.
type QueryParams struct {
	Page     int
	Limit    int
	Filters  []*FilterExpr
	Sorts    []SortExpr
	Includes []string // relation keys to load inline
	Fields   []string // DB column names to SELECT; empty = SELECT table.*

	// NestedIncludes maps a relation key in Includes to relation keys on *that*
	// model, loaded one level further down — what ?include=author.company asks
	// for. Nil for the flat case, which is why Includes keeps its meaning and
	// existing readers of it are unaffected.
	//
	// One level only. Depth is capped at parse time (MaxIncludeDepth) because
	// each level multiplies the number of queries and the tree is client-supplied.
	// A key here is always present in Includes too: the parent is what the child
	// hangs off, so asking for a.b implies a.
	NestedIncludes map[string][]string

	// Search holds the trimmed ?q= full-text search query, "" when absent. When
	// non-empty the DB step adds the driver's native FTS predicate over the
	// model's mfx:"searchable" columns and orders results by relevance. Only set
	// on models that declare searchable fields; ParseQueryParams rejects ?q= on
	// any other model with a 400.
	Search string

	// Cursor, when non-nil, switches the list query to keyset (cursor)
	// pagination: the DB step walks the dataset ordered by (cursor field, id)
	// with a WHERE bound instead of LIMIT/OFFSET, and skips the COUNT. Set by
	// ParseQueryParams when ?cursor= is present on a cursor-enabled model.
	Cursor *CursorParams

	// SkipCount drops the COUNT that fills meta.total on an offset list, what
	// ?count=false asks for. The count runs over the whole filtered set on every
	// page, so on a large table it can cost more than the page itself, and a
	// client that only pages forward never reads the number it paid for.
	//
	// False — the zero value — counts, which is what every QueryParams built
	// outside the HTTP parser wants. Read it through WantsTotal rather than
	// directly: cursor mode already skips the count for its own reasons.
	SkipCount bool

	// offset, when positive, is the row offset Offset() reports instead of the
	// one Page and Limit imply. Set only by overFetch, whose probe query reads
	// one row further than the page without starting one row later.
	offset int
}

// WantsTotal reports whether a list query should run the COUNT that fills
// meta.total. A DBAdapter that skips it returns -1 as the total, which is
// distinguishable from the 0 an empty result set counts to.
//
// Both reasons to skip are collected here so an adapter has one question to
// ask: keyset pagination reports has_more instead of a total, and ?count=false
// declines the count on an offset page.
func (q *QueryParams) WantsTotal() bool {
	return q == nil || (q.Cursor == nil && !q.SkipCount)
}

// Offset returns the DB offset for the current page. Hand-built QueryParams
// outside the HTTP parser saturate at MaxInt instead of wrapping negative.
func (q *QueryParams) Offset() int {
	if q == nil {
		return 0
	}
	if q.offset > 0 {
		return q.offset
	}
	if q.Page <= 1 || q.Limit <= 0 {
		return 0
	}
	pageIndex := q.Page - 1
	if pageIndex > maxInt/q.Limit {
		return maxInt
	}
	return pageIndex * q.Limit
}

// HasInclude reports whether key is in the include list.
func (q *QueryParams) HasInclude(key string) bool {
	for _, k := range q.Includes {
		if k == key {
			return true
		}
	}
	return false
}

// ParseQueryParams parses page, limit, filter, sort, and include parameters.
//
//	?page=2&limit=25
//	?filter=status:eq:active&filter=author.role:neq:banned
//	?sort=created_at:desc,title:asc
//	?include=author,category
func ParseQueryParams(r *http.Request, model *ModelMeta, reg RegistryAccessor) (*QueryParams, error) {
	return parseQueryParams(r, model, reg, defaultQueryLimits)
}

func parseQueryParams(r *http.Request, model *ModelMeta, reg RegistryAccessor, limits QueryLimits) (*QueryParams, error) {
	requestURI := r.RequestURI
	if requestURI == "" && r.URL != nil {
		requestURI = r.URL.RequestURI()
	}
	if limits.MaxURLBytes > 0 && len(requestURI) > limits.MaxURLBytes {
		return nil, fmt.Errorf("request URI exceeds %d bytes", limits.MaxURLBytes)
	}

	q := &QueryParams{Page: defaultPage, Limit: defaultLimit}
	query := r.URL.Query()

	// ── pagination ────────────────────────────────────────────────────────────
	if p := query.Get("page"); p != "" {
		n, err := strconv.Atoi(p)
		if err != nil || n < 1 || n > maxPage {
			return nil, fmt.Errorf("invalid page %q", p)
		}
		q.Page = n
	}
	if l := query.Get("limit"); l != "" {
		n, err := strconv.Atoi(l)
		if err != nil || n < 1 {
			return nil, fmt.Errorf("invalid limit %q", l)
		}
		if n > maxLimit {
			n = maxLimit
		}
		q.Limit = n
	}

	// ── filters ───────────────────────────────────────────────────────────────
	// Accepts both ?filter=x and ?filter[N]=x (bracket syntax for OR groups).
	// Keys like ?filter[non-digit]=x are rejected with a 400.
	filterCount := 0
	filterGroups := make(map[int]int)
	for key, vals := range query {
		m := filterKeyRe.FindStringSubmatch(key)
		if m == nil {
			// Not a filter key at all — ignore.
			// But reject filter[anything-non-digit] explicitly.
			if strings.HasPrefix(key, "filter[") {
				return nil, fmt.Errorf("invalid filter key %q: bracket index must be a non-negative integer (e.g. filter[0])", key)
			}
			continue
		}
		// No bracket → ungrouped (-1). Bracket ?filter[N]= → OR group, mapped
		// onto N+1 so that the internal sentinel for "ungrouped" (Group <= 0,
		// incl. the FilterExpr zero value) stays distinct from a user's group 0.
		group := -1
		if m[1] != "" {
			n, err := strconv.Atoi(m[1])
			if err != nil || n >= int(^uint(0)>>1) {
				return nil, fmt.Errorf("invalid filter key %q: bracket index is too large", key)
			}
			group = n + 1
			if _, exists := filterGroups[group]; !exists {
				if limits.MaxFilterGroups > 0 && len(filterGroups) >= limits.MaxFilterGroups {
					return nil, fmt.Errorf("too many filter groups: maximum is %d", limits.MaxFilterGroups)
				}
				filterGroups[group] = 0
			}
		}
		for _, raw := range vals {
			filterCount++
			if limits.MaxFilterClauses > 0 && filterCount > limits.MaxFilterClauses {
				return nil, fmt.Errorf("too many filter clauses: maximum is %d", limits.MaxFilterClauses)
			}
			if group > 0 {
				filterGroups[group]++
				if limits.MaxFiltersPerGroup > 0 && filterGroups[group] > limits.MaxFiltersPerGroup {
					return nil, fmt.Errorf("too many clauses in filter group %d: maximum is %d", group-1, limits.MaxFiltersPerGroup)
				}
			}
			expr, err := ParseFilterParam(raw, model, reg)
			if err != nil {
				return nil, fmt.Errorf("filter: %w", err)
			}
			expr.Group = group
			q.Filters = append(q.Filters, expr)
		}
	}

	// Validate: all filters in the same OR group must target the same table.
	if err := validateFilterGroups(q.Filters, model.TableName); err != nil {
		return nil, err
	}

	// ── sort ──────────────────────────────────────────────────────────────────
	// ?sort=created_at:desc,title:asc
	if s := query.Get("sort"); s != "" {
		if n := countCSVTerms(s); limits.MaxSortFields > 0 && n > limits.MaxSortFields {
			return nil, fmt.Errorf("too many sort fields: maximum is %d", limits.MaxSortFields)
		}
		for _, part := range strings.Split(s, ",") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			sp := strings.SplitN(part, ":", 2)
			name := sp[0]
			dir := SortAsc
			if len(sp) == 2 {
				switch strings.ToLower(sp[1]) {
				case "desc":
					dir = SortDesc
				case "asc":
					dir = SortAsc
				default:
					return nil, fmt.Errorf("invalid sort direction %q (want asc or desc)", sp[1])
				}
			}
			// A "." references a BelongsTo relation field, e.g. vendor.name.
			if strings.Contains(name, ".") {
				se, err := resolveNestedSort(name, dir, model, reg)
				if err != nil {
					return nil, err
				}
				q.Sorts = append(q.Sorts, se)
				continue
			}
			f := model.FieldByJSONName(name)
			if f == nil {
				f = model.FieldByDBName(name)
			}
			if f == nil {
				return nil, fmt.Errorf("sort field %q not found on model %s", name, model.Name)
			}
			if f.Tags.Encrypted {
				return nil, errEncryptedSort(name)
			}
			if !f.Tags.Sortable {
				return nil, fmt.Errorf("field %q is not sortable (%s)",
					name, howToAllow(f.Tags.DBName, "sortable"))
			}
			q.Sorts = append(q.Sorts, SortExpr{DBName: f.Tags.DBName, Direction: dir})
		}
	}

	// ── includes ─────────────────────────────────────────────────────────────
	if inc := query.Get("include"); inc != "" {
		if n := countCSVTerms(inc); limits.MaxIncludes > 0 && n > limits.MaxIncludes {
			return nil, fmt.Errorf("too many includes: maximum is %d", limits.MaxIncludes)
		}
		if err := parseIncludes(q, inc, model, reg); err != nil {
			return nil, err
		}
	}

	// ── select (field projection) ────────────────────────────────────────────
	// ?select=id,name,department → only those columns are SELECTed from the DB.
	// Hidden and write-only fields are still stripped in the response step.
	if sel := query.Get("select"); sel != "" {
		if n := countCSVTerms(sel); limits.MaxSelectFields > 0 && n > limits.MaxSelectFields {
			return nil, fmt.Errorf("too many select fields: maximum is %d", limits.MaxSelectFields)
		}
		for _, name := range strings.Split(sel, ",") {
			name = strings.TrimSpace(name)
			if name == "" {
				continue
			}
			f := model.FieldByJSONName(name)
			if f == nil {
				f = model.FieldByDBName(name)
			}
			if f == nil {
				return nil, fmt.Errorf("select field %q not found on model %s", name, model.Name)
			}
			q.Fields = append(q.Fields, f.Tags.DBName)
		}
	}

	// ── full-text search (?q=) ────────────────────────────────────────────────
	// FTS uses the DB's native ranking/stemming/tokenisation over the model's
	// mfx:"searchable" fields and is deliberately separate from ?filter=. An empty
	// value is treated as no search; a non-empty value on a model with no
	// searchable fields is rejected so a typo'd model never silently ignores it.
	if raw := strings.TrimSpace(query.Get("q")); raw != "" {
		if len(model.SearchFields) == 0 {
			return nil, fmt.Errorf(
				"full-text search (?q=) is not enabled for model %s (tag at least one field mfx:\"searchable\")",
				model.Name)
		}
		q.Search = raw
	}

	// ── cursor (keyset pagination) ────────────────────────────────────────────
	// The presence of ?cursor (even with an empty value, which means "first
	// page") switches an opted-in model to keyset mode. It supersedes ?page; the
	// cursor field (+ id) drives the ordering, so any ?sort= is restricted to the
	// cursor field, where it only sets the walk direction.
	if raw, ok := query["cursor"]; ok {
		// Relevance ordering (?q=) and keyset ordering are mutually exclusive —
		// the cursor walk is fixed to (cursor field, id), not match rank.
		if q.Search != "" {
			return nil, fmt.Errorf("full-text search (?q=) cannot be combined with ?cursor= pagination")
		}
		cur, err := parseCursorParam(raw, model, q.Sorts)
		if err != nil {
			return nil, err
		}
		q.Cursor = cur
		q.Sorts = nil // the cursor ordering is authoritative
		// A projection must still carry the cursor field and id so the adapter
		// can build the next-page token from the last returned row.
		if len(q.Fields) > 0 {
			q.Fields = ensureCols(q.Fields, model.CursorField, "id")
		}
	}

	// ── count (total suppression) ──────────────────────────────────────────
	// ?count=false drops the COUNT behind meta.total, and with it meta.pages;
	// the page reports has_more instead. Parsed after the cursor block because
	// the two overlap.
	if raw, ok := query["count"]; ok {
		want, valid := parseBoolWord(raw[len(raw)-1])
		if !valid {
			return nil, fmt.Errorf("invalid count %q (want true or false)", raw[len(raw)-1])
		}
		// Keyset pagination has no total to give. Skipping it is what already
		// happens, so ?count=false agrees; ?count=true asks for a number the
		// cursor response cannot carry, and answering it silently would look to
		// the client exactly like a total that happened to be missing.
		if want && q.Cursor != nil {
			return nil, fmt.Errorf("?count=true cannot be combined with ?cursor= pagination, which reports has_more instead of a total")
		}
		q.SkipCount = !want
	}

	return q, nil
}

func countCSVTerms(raw string) int {
	count := 0
	for _, term := range strings.Split(raw, ",") {
		if strings.TrimSpace(term) != "" {
			count++
		}
	}
	return count
}

// parseIncludes fills q.Includes and q.NestedIncludes from a raw ?include=
// value: a comma-separated list whose entries may carry one dot, naming a
// relation on the related model ("author.company").
//
// Every segment is resolved against a real relation and a bad one is an error,
// not an omission. An include the server quietly ignores looks to the client
// exactly like a relation that happens to be empty, which is the failure mode
// mfx tag validation was tightened to end (MS-L11).
func parseIncludes(q *QueryParams, raw string, model *ModelMeta, reg RegistryAccessor) error {
	seen := make(map[string]bool)
	for _, entry := range strings.Split(raw, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		segs := strings.Split(entry, ".")
		if len(segs) > MaxIncludeDepth {
			return fmt.Errorf(
				"include %q is too deep: at most %d levels are supported (a.b), got %d",
				entry, MaxIncludeDepth, len(segs))
		}

		root := strings.TrimSpace(segs[0])
		rel := model.RelationByKey(root)
		if rel == nil {
			return fmt.Errorf("include %q is not a relation on model %s", root, model.Name)
		}
		// Asking for a.b implies a: the parent is what the child hangs off.
		if !seen[root] {
			seen[root] = true
			q.Includes = append(q.Includes, root)
		}
		if len(segs) == 1 {
			continue
		}

		child := strings.TrimSpace(segs[1])
		if reg == nil {
			return fmt.Errorf("include %q: nested includes need the registry", entry)
		}
		relModel, ok := reg.Get(rel.RelatedModel)
		if !ok {
			return fmt.Errorf("include %q: model %s is not registered", entry, rel.RelatedModel)
		}
		if relModel.RelationByKey(child) == nil {
			return fmt.Errorf("include %q: %q is not a relation on model %s",
				entry, child, relModel.Name)
		}
		if q.NestedIncludes == nil {
			q.NestedIncludes = make(map[string][]string, 1)
		}
		if !slices.Contains(q.NestedIncludes[root], child) {
			q.NestedIncludes[root] = append(q.NestedIncludes[root], child)
		}
	}
	return nil
}
