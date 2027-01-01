package maniflex

import (
	"fmt"
	"log/slog"
	"net/http"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"
)

// GenerateSpec builds a complete OpenAPI 3.1.0 document from all registered
// models and custom actions. It is called by the default Generate pipeline step
// and can be called directly by middleware to get the base spec before customisation.
//
// The optional trailing search argument documents the built-in /search endpoint
// when the app enabled it via Server.EnableGlobalSearch; it is variadic only so
// existing direct callers keep compiling.
// GenerateSpec builds the OpenAPI document for a registry.
//
// p is the request pipeline, consulted so each model operation documents the
// statuses its middleware can answer with — 401 and 403 wherever an Auth step
// middleware applies, plus anything declared with [DocumentsResponse]. Pass nil
// to describe the models alone; the document is then narrower than the server's
// real behaviour (audit OAS-2).
func GenerateSpec(reg RegistryAccessor, cfg *Config, actions []ActionConfig, p *Pipeline, search ...*GlobalSearchConfig) *OpenAPISpec {
	models := reg.All()

	spec := &OpenAPISpec{
		OpenAPI: "3.1.0",
		Info: OpenAPIInfo{
			Title:   "maniflex API",
			Version: "1.0.0",
			Description: fmt.Sprintf(
				"Auto-generated REST API. Base path: %s", cfg.PathPrefix),
		},
		Servers: []OpenAPIServer{
			{URL: cfg.PathPrefix, Description: "Default server"},
		},
		Paths:      make(map[string]PathItem),
		Components: OpenAPIComponents{Schemas: make(map[string]*OASSchema)},
	}

	// One tag per model for Swagger UI grouping
	for _, m := range models {
		spec.Tags = append(spec.Tags, OpenAPITag{
			Name:        m.Name,
			Description: fmt.Sprintf("Operations on %s", m.TableName),
		})
	}

	for _, m := range models {
		buildModelSchemas(spec, m, reg)
		// Headless models mount no REST routes, so emit their schema (still
		// referenced by relations and custom actions) but no auto-generated paths.
		if m.Config.Headless {
			continue
		}
		buildModelPaths(spec, m, cfg, p)
	}

	// Add standalone file endpoints when storage is configured
	if cfg.FilesConfig.MountEndpoints {
		buildFileEndpointPaths(spec)
	}

	buildActionPaths(spec, actions)

	// Built-in cross-model search endpoint (4.10), when enabled.
	if len(search) > 0 && search[0] != nil {
		buildGlobalSearchPath(spec, search[0], reg)
	}

	// Sort paths for deterministic output
	sortedPaths := make(map[string]PathItem, len(spec.Paths))
	keys := make([]string, 0, len(spec.Paths))
	for k := range spec.Paths {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		sortedPaths[k] = spec.Paths[k]
	}
	spec.Paths = sortedPaths

	return spec
}

// ── Schema generation ─────────────────────────────────────────────────────────

// buildModelSchemas adds three schemas to components.schemas for model m:
//
//   - {Name}         — full response schema (excludes writeOnly, includes readOnly)
//   - {Name}Create   — POST body schema (excludes readOnly, marks required fields)
//   - {Name}Update   — PATCH body schema (excludes readOnly, nothing required)
func buildModelSchemas(spec *OpenAPISpec, m *ModelMeta, reg RegistryAccessor) {
	full := &OASSchema{
		Type:       "object",
		Properties: make(map[string]*OASSchema),
	}
	create := &OASSchema{
		Type:       "object",
		Properties: make(map[string]*OASSchema),
	}
	update := &OASSchema{
		Type:       "object",
		Properties: make(map[string]*OASSchema),
	}

	for _, f := range m.Fields {
		if f.Tags.DBName == "id" {
			// id always appears in responses but never in write bodies
			full.Properties["id"] = &OASSchema{Type: "string", Format: "uuid", ReadOnly: true}
			continue
		}

		schema := modelFieldSchema(&f)

		jn := f.Tags.JSONName

		// ── full (response) schema ────────────────────────────────────────────
		if !f.Tags.Hidden {
			s := copySchema(schema)
			if f.Tags.Readonly || f.Tags.Immutable {
				s.ReadOnly = true
			}
			if f.Tags.WriteOnly {
				s.WriteOnly = true
			}
			applyFieldValidation(s, f)
			if f.Tags.File {
				s.Description = fileFieldDescription(f)
			}
			full.Properties[jn] = s
		}

		// ── create schema ─────────────────────────────────────────────────────
		if !f.Tags.Readonly && !f.Tags.Hidden {
			s := copySchema(schema)
			if f.Tags.WriteOnly {
				s.WriteOnly = true
			}
			applyFieldValidation(s, f)
			if f.Tags.File {
				s.Description = fileFieldDescription(f) +
					". Supply via multipart upload or as a pre-uploaded storage key string."
			}
			create.Properties[jn] = s
			if f.Tags.Required {
				create.Required = append(create.Required, jn)
			}
		}

		// ── update schema ─────────────────────────────────────────────────────
		// Immutable fields cannot be changed after creation — exclude from PATCH
		if !f.Tags.Readonly && !f.Tags.Hidden && !f.Tags.Immutable {
			s := copySchema(schema)
			if f.Tags.WriteOnly {
				s.WriteOnly = true
			}
			applyFieldValidation(s, f)
			if f.Tags.File {
				s.Description = fileFieldDescription(f) +
					". Supply via multipart upload or as a pre-uploaded storage key string."
			}
			update.Properties[jn] = s
			// Nothing is required in a PATCH body
		}
	}

	// Embed relation schemas into the full response schema
	for _, rel := range m.Relations {
		// Skip relations whose target model is not registered. The field
		// scanner creates a BelongsTo for every convention FK (e.g. a
		// `RelatedID` field → relation to model "Related") even when no such
		// model exists and no companion struct field resolves it. Emitting a
		// $ref to an absent component schema produces a dangling reference
		// that breaks OpenAPI validators and client codegen (10.7).
		if _, ok := reg.Get(rel.RelatedModel); !ok {
			continue
		}
		switch rel.Kind {
		case BelongsTo:
			full.Properties[rel.RelationKey] = &OASSchema{
				AnyOf: []*OASSchema{
					ref(rel.RelatedModel),
					{Type: "null"},
				},
				Description: fmt.Sprintf("Populated when ?include=%s is requested", rel.RelationKey),
				ReadOnly:    true,
			}
		case HasMany:
			full.Properties[rel.RelationKey] = &OASSchema{
				Type:        "array",
				Items:       ref(rel.RelatedModel),
				Description: fmt.Sprintf("Populated when ?include=%s is requested", rel.RelationKey),
				ReadOnly:    true,
			}
		}
	}

	addComputedProperties(full, m)

	sort.Strings(create.Required)

	spec.Components.Schemas[m.Name] = full
	spec.Components.Schemas[m.Name+"Create"] = create
	spec.Components.Schemas[m.Name+"Update"] = update

	// Envelope schemas for list and single-record responses
	spec.Components.Schemas[m.Name+"ListResponse"] = listEnvelopeSchema(m.Name)
	spec.Components.Schemas[m.Name+"Response"] = singleEnvelopeSchema(m.Name)
}

// addComputedProperties emits every registered computed field into the model's
// response schema. They appear in every read response but are never accepted in
// a write body, so they are readOnly and belong to the full schema alone.
//
// A field with no declared ComputedSchema is emitted with no type: the callbacks
// return `any`, so the framework genuinely cannot know one, and inventing a type
// would put a claim in the spec that nothing enforces. Untyped-but-present still
// beats absent — a generated client at least knows the field exists.
func addComputedProperties(full *OASSchema, m *ModelMeta) {
	m.mu.RLock()
	computed := m.Computed
	m.mu.RUnlock()

	for _, c := range computed {
		// A collision with a real field is rejected at registration; guard anyway
		// rather than let a hand-built ModelMeta overwrite a stored column here.
		if _, taken := full.Properties[c.Name]; taken {
			continue
		}
		s := copySchema(c.Schema) // copy: never mutate the registered schema
		if s == nil {
			s = &OASSchema{} // no declared type — any
		}
		s.ReadOnly = true
		if s.Description == "" {
			s.Description = "Computed field — derived on read, not stored and not writable."
		}
		full.Properties[c.Name] = s
	}
}

// ── Path generation ───────────────────────────────────────────────────────────

func buildModelPaths(spec *OpenAPISpec, m *ModelMeta, cfg *Config, p *Pipeline) {
	tag := m.Name
	collectionPath := "/" + m.TableName
	itemPath := "/" + m.TableName + "/{id}"

	idParam := OASParameter{
		Name:     "id",
		In:       "path",
		Required: true,
		Schema:   &OASSchema{Type: "string", Format: "uuid"},
	}

	// For models with file fields, offer both JSON and multipart content types.
	createContent := jsonContent(ref(m.Name + "Create"))
	updateContent := jsonContent(ref(m.Name + "Update"))
	if m.HasFileFields() && cfg.FilesConfig.Storage != nil {
		createContent = withMultipartContent(createContent, spec, m, "Create")
		updateContent = withMultipartContent(updateContent, spec, m, "Update")
	}

	// Singleton models expose only GET + PATCH on the bare path (no id, no
	// POST/DELETE/list), matching the routes mountModel registers for them.
	if m.Config.Singleton {
		buildSingletonPaths(spec, m, collectionPath, tag, updateContent)
		return
	}

	// ── Collection: GET + POST ────────────────────────────────────────────────
	spec.Paths[collectionPath] = PathItem{
		Get: &OASOperation{
			OperationID: "list" + m.Name,
			Summary:     "List " + m.Name + " records",
			Tags:        []string{tag},
			Parameters:  listParameters(m),
			Responses: map[string]OASResponse{
				"200": {
					Description: "Paginated list of " + m.Name + " records",
					Content:     jsonContent(ref(m.Name + "ListResponse")),
				},
				"400": errResponse("Invalid query parameters"),
			},
		},
		Post: &OASOperation{
			OperationID: "create" + m.Name,
			Summary:     "Create a " + m.Name,
			Tags:        []string{tag},
			RequestBody: &OASRequestBody{
				Required:    true,
				Description: m.Name + " fields",
				Content:     createContent,
			},
			Responses: map[string]OASResponse{
				"201": {
					Description: m.Name + " created",
					Content:     jsonContent(ref(m.Name + "Response")),
				},
				"400": errResponse("Malformed request body"),
				"422": errResponse("Validation error"),
			},
		},
	}

	// ── Item: GET + PATCH + DELETE ────────────────────────────────────────────
	spec.Paths[itemPath] = PathItem{
		Get: &OASOperation{
			OperationID: "get" + m.Name,
			Summary:     "Get a " + m.Name + " by ID",
			Tags:        []string{tag},
			Parameters:  append([]OASParameter{idParam}, includeParameter(m)),
			Responses: map[string]OASResponse{
				"200": {
					Description: m.Name + " record",
					Content:     jsonContent(ref(m.Name + "Response")),
				},
				"404": errResponse(m.Name + " not found"),
			},
		},
		Patch: &OASOperation{
			OperationID: "update" + m.Name,
			Summary:     "Partially update a " + m.Name,
			Tags:        []string{tag},
			Parameters:  []OASParameter{idParam},
			RequestBody: &OASRequestBody{
				Required:    true,
				Description: "Fields to update",
				Content:     updateContent,
			},
			Responses: map[string]OASResponse{
				"200": {
					Description: "Updated " + m.Name,
					Content:     jsonContent(ref(m.Name + "Response")),
				},
				"404": errResponse(m.Name + " not found"),
				"422": errResponse("Validation error"),
			},
		},
		Delete: &OASOperation{
			OperationID: "delete" + m.Name,
			Summary:     "Delete a " + m.Name,
			Tags:        []string{tag},
			Parameters:  []OASParameter{idParam},
			Responses: map[string]OASResponse{
				"204": {Description: m.Name + " deleted"},
				"404": errResponse(m.Name + " not found"),
			},
		},
	}

	// ── Pipeline-derived responses ────────────────────────────────────────────
	// The five operations above document what their own shape implies. What the
	// pipeline can answer with — 401/403 from the Auth step, 412 from
	// OptimisticLock, 409, 503, 504, and anything an application declared with
	// DocumentsResponse — is derived per operation, since it depends on
	// middleware filters and configuration rather than on the model (audit OAS-2).
	collection := spec.Paths[collectionPath]
	mergeResponses(collection.Get, pipelineResponses(p, cfg, m, OpList))
	mergeResponses(collection.Post, pipelineResponses(p, cfg, m, OpCreate))
	spec.Paths[collectionPath] = collection

	item := spec.Paths[itemPath]
	mergeResponses(item.Get, pipelineResponses(p, cfg, m, OpRead))
	mergeResponses(item.Patch, pipelineResponses(p, cfg, m, OpUpdate))
	mergeResponses(item.Delete, pipelineResponses(p, cfg, m, OpDelete))

	// The conditional-write handshake, both halves: a read hands back the ETag,
	// and the write sends it as If-Match. Documented only where the DB step
	// actually compares one, so the spec does not describe a check that is off.
	if m.Config.OptimisticLock {
		if r, ok := item.Get.Responses["200"]; ok {
			r.Headers = etagHeader()
			item.Get.Responses["200"] = r
		}
		item.Patch.Parameters = append(item.Patch.Parameters, ifMatchParameter())
		item.Delete.Parameters = append(item.Delete.Parameters, ifMatchParameter())
	}
	spec.Paths[itemPath] = item

	// ── Opt-in collection routes ──────────────────────────────────────────────
	// Each mirrors a branch in mountModel; the condition must match it exactly,
	// or the spec describes an endpoint that 404s (or omits one that works).
	// TestOpenAPIRouteParity walks the router and fails on either.

	if m.Config.ExportEnabled {
		buildExportPath(spec, m, collectionPath, tag)
	}

	if m.Config.AggregateEnabled {
		buildAggregatePath(spec, m, cfg, collectionPath, tag)
	}

	// Per-model attachment routes (3B.3a): one path per mfx:"file" field,
	// mounted only when storage is configured (matches router.go behaviour).
	if cfg.FilesConfig.Storage != nil {
		for _, ff := range m.FileFields() {
			// Presigned-upload mint route (R5). It hangs off the collection, not
			// the item: the record need not exist yet, which is what lets a
			// create-time file field use it at all.
			if ff.Tags.PresignedUpload {
				buildPresignUploadPath(spec, m, ff, collectionPath, tag)
			}
			if ff.IsFileList() {
				continue // no attachment route is mounted for a key list
			}
			fieldName := ff.Tags.JSONName
			respContent := map[string]OASMediaType{
				"application/octet-stream": {Schema: &OASSchema{Type: "string", Format: "binary"}},
			}
			if len(ff.Tags.Accept) > 0 {
				// Surface the field's accept-list as a schema hint on the
				// response so clients know what MIME types may come back.
				for _, mt := range ff.Tags.Accept {
					if _, exists := respContent[mt]; !exists {
						respContent[mt] = OASMediaType{
							Schema: &OASSchema{Type: "string", Format: "binary"},
						}
					}
				}
			}
			spec.Paths[itemPath+"/"+fieldName] = PathItem{
				Get: &OASOperation{
					OperationID: "get" + m.Name + capitalize(fieldName) + "File",
					Summary:     "Download the " + fieldName + " file of a " + m.Name,
					Description: "Streams the file referenced by the " + m.Name + "." + fieldName +
						" field. Runs through the same Auth pipeline as GET " + itemPath + ".",
					Tags:       []string{tag},
					Parameters: []OASParameter{idParam},
					Responses: map[string]OASResponse{
						"200": {Description: "File contents", Content: respContent},
						"404": errResponse(m.Name + " or file not found"),
					},
				},
			}
		}
	}

	// Soft-delete restore (5.19). Both halves of the router's condition matter:
	// a hard-delete model leaves nothing to restore and mounts no route, however
	// its RestoreEnabled is set.
	if m.Config.RestoreEnabled && m.SoftDelete.Enabled {
		buildRestorePath(spec, m, itemPath, tag, idParam)
	}

	// Per-record version history (audit MS-4). The history model itself is
	// Headless and contributes no paths of its own, so without this the route
	// the router mounts would be missing from the spec entirely.
	if m.Config.Versioned {
		spec.Paths[itemPath+"/history"] = PathItem{
			Get: &OASOperation{
				OperationID: "get" + m.Name + "History",
				Summary:     "Get the change history of a " + m.Name,
				Description: "Returns this record's version history, newest first. Runs the " +
					"same Auth pipeline as GET " + itemPath + ": a caller who cannot read the " +
					"record cannot read its history, and receives the same 404.",
				Tags: []string{tag},
				Parameters: []OASParameter{
					idParam,
					{
						Name: "page", In: "query",
						Description: fmt.Sprintf("Page number (1-based, max %d)", maxPage),
						Schema: &OASSchema{Type: "integer", Minimum: float64ptr(1),
							Maximum: float64ptr(maxPage)},
					},
					{
						Name: "limit", In: "query",
						Description: "Rows per page (default 20)",
						Schema:      &OASSchema{Type: "integer", Minimum: float64ptr(1)},
					},
				},
				Responses: map[string]OASResponse{
					"200": {
						Description: "History rows, newest first",
						Content:     jsonContent(ref(m.Name + "HistoryListResponse")),
					},
					"404": errResponse(m.Name + " not found"),
				},
			},
		}
	}
}

// buildSingletonPaths registers the GET + PATCH operations for a
// ModelConfig.Singleton model under its bare collection path.
func buildSingletonPaths(spec *OpenAPISpec, m *ModelMeta, collectionPath, tag string, updateContent map[string]OASMediaType) {
	spec.Paths[collectionPath] = PathItem{
		Get: &OASOperation{
			OperationID: "get" + m.Name,
			Summary:     "Get the " + m.Name + " singleton",
			Tags:        []string{tag},
			Responses: map[string]OASResponse{
				"200": {
					Description: m.Name + " record",
					Content:     jsonContent(ref(m.Name + "Response")),
				},
			},
		},
		Patch: &OASOperation{
			OperationID: "update" + m.Name,
			Summary:     "Update the " + m.Name + " singleton",
			Tags:        []string{tag},
			RequestBody: &OASRequestBody{
				Required:    true,
				Description: "Fields to update",
				Content:     updateContent,
			},
			Responses: map[string]OASResponse{
				"200": {
					Description: "Updated " + m.Name,
					Content:     jsonContent(ref(m.Name + "Response")),
				},
				"422": errResponse("Validation error"),
			},
		},
	}
}

// ── Opt-in route documentation ────────────────────────────────────────────────
//
// Each builder documents one branch of mountModel. They were absent for four
// releases: the routes mounted, worked, and were described nowhere, so a client
// generated from the spec could not call them and the docs' claim that the
// aggregate endpoint "is in the OpenAPI spec" was simply untrue.

// buildExportPath documents GET /{table}/export (ModelConfig.ExportEnabled).
//
// The export reuses the list query path, so it takes the same ?filter=, ?sort=,
// ?q= and ?include= — but not ?page=/?limit=: an export is deliberately
// unpaginated and capped at ModelConfig.MaxExportRows instead, so advertising
// pagination would advertise a knob that does nothing.
func buildExportPath(spec *OpenAPISpec, m *ModelMeta, collectionPath, tag string) {
	params := []OASParameter{
		{
			Name: "format", In: "query",
			Description: "Output format. Defaults to csv; any other value is a 400.",
			Schema: &OASSchema{
				Type: "string",
				Enum: stringsToAny([]string{string(ExportFormatCSV), string(ExportFormatXLSX)}),
			},
		},
	}
	params = append(params, exportQueryParameters(m)...)

	maxRows := m.Config.MaxExportRows
	if maxRows <= 0 {
		maxRows = DefaultMaxExportRows
	}

	spec.Paths[collectionPath+"/export"] = PathItem{
		Get: &OASOperation{
			OperationID: "export" + m.Name,
			Summary:     "Export " + m.Name + " records as CSV or XLSX",
			Description: fmt.Sprintf(
				"Streams the filtered result set as a file attachment. Runs the same Auth "+
					"pipeline as GET %s, so tenancy and row-isolation middleware apply "+
					"unchanged. Hidden and writeonly fields are excluded from the output. "+
					"The result is not paginated: it is capped at %d rows, and an export that "+
					"would exceed the cap is refused with 413 rather than silently truncated.",
				collectionPath, maxRows),
			Tags:       []string{tag},
			Parameters: params,
			Responses: map[string]OASResponse{
				"200": {
					Description: "The export file, with a Content-Disposition attachment filename.",
					Content: map[string]OASMediaType{
						"text/csv": {Schema: &OASSchema{Type: "string"}},
						"application/vnd.openxmlformats-officedocument.spreadsheetml.sheet": {
							Schema: &OASSchema{Type: "string", Format: "binary"},
						},
					},
				},
				"400": errResponse("Invalid ?format= or query parameters"),
				"413": errResponse(fmt.Sprintf(
					"Export exceeds the %d-row cap — tighten the filters", maxRows)),
				"503": errResponse("Too many concurrent exports; retry after the Retry-After interval"),
			},
		},
	}
}

// exportQueryParameters is listParameters minus the pagination controls, which
// the export path overrides. Filtering by name rather than slicing keeps this
// correct when listParameters gains or reorders a parameter.
func exportQueryParameters(m *ModelMeta) []OASParameter {
	var out []OASParameter
	for _, p := range listParameters(m) {
		switch p.Name {
		case "page", "limit", "cursor", "count":
			continue
		}
		out = append(out, p)
	}
	return out
}

// buildAggregatePath documents GET /{table}/aggregate
// (ModelConfig.AggregateEnabled).
//
// The whole aggregation travels in ?aggregate= as URL-encoded JSON, so the
// parameter's description carries the shape of that document — there is nowhere
// else in an OpenAPI operation to put the schema of a JSON-in-a-query-string
// value, and a client that does not know the shape cannot call the endpoint at
// all.
func buildAggregatePath(spec *OpenAPISpec, m *ModelMeta, cfg *Config, collectionPath, tag string) {
	limits := m.Config.QueryLimits
	if limits.DefaultAggregateRows == 0 {
		limits.DefaultAggregateRows = cfg.QueryLimits.DefaultAggregateRows
	}
	if limits.MaxAggregateRows == 0 {
		limits.MaxAggregateRows = cfg.QueryLimits.MaxAggregateRows
	}

	// Only filterable/sortable columns may be aggregated — the same allow-list
	// aggregateAllowedColumns enforces at request time. Naming them here is what
	// stops a client discovering the rule one 400 at a time.
	aggregatable := filterableFields(m, func(f FieldMeta) bool {
		return f.Tags.Filterable || f.Tags.Sortable
	})

	desc := "The aggregation, as a URL-encoded JSON document. Shape: " +
		`{"select": [{"op": "...", "field": "...", "as": "..."}], "group_by": ["..."], ` +
		`"where": [{"field": "...", "operator": "...", "value": ...}], ` +
		`"having": [{"alias": "...", "operator": "...", "value": ...}], ` +
		`"order_by": [{"field": "...", "direction": "asc|desc"}], "limit": 0}. ` +
		"op is one of count, count_distinct, sum, avg, min, max; omit field on count " +
		"for COUNT(*). where takes the same operators as ?filter=. order_by names a " +
		"select alias or a group_by column. " +
		"Aggregatable fields: " + strings.Join(aggregatable, ", ")
	if exprs := exposedAggregateExprs(m); len(exprs) > 0 {
		desc += ". Registered expressions usable in select.field: " + strings.Join(exprs, ", ")
	}
	if limits.DefaultAggregateRows > 0 {
		desc += fmt.Sprintf(". limit defaults to %d", limits.DefaultAggregateRows)
		if limits.MaxAggregateRows > 0 {
			desc += fmt.Sprintf(" and is clamped to %d", limits.MaxAggregateRows)
		}
	}

	// A group row is one flat object of aggregate aliases and group_by columns.
	// Its keys come from the request, so the schema cannot name them.
	groupRow := &OASSchema{
		Type: "object",
		Description: "One group. Keys are the group_by columns and the aggregate " +
			"aliases requested in ?aggregate=. Numeric aggregates are JSON numbers " +
			"on every driver.",
	}

	spec.Paths[collectionPath+"/aggregate"] = PathItem{
		Get: &OASOperation{
			OperationID: "aggregate" + m.Name,
			Summary:     "Grouped aggregation over " + m.Name + " records",
			Description: fmt.Sprintf(
				"Runs a validated GROUP BY over %s and returns the group rows. It dispatches "+
					"as the list operation, so any Auth or tenancy middleware registered for "+
					"OpList applies unchanged, and request ?filter= conditions — including "+
					"middleware-injected force-filters — are AND-ed into the aggregate WHERE. "+
					"Every referenced field must be filterable or sortable, so the endpoint "+
					"cannot aggregate a hidden column. The aggregation travels in the query "+
					"string rather than a body because a GET body is dropped by many proxies "+
					"and cannot be sent by fetch() at all; a request body is not read.",
				m.TableName),
			Tags: []string{tag},
			Parameters: append([]OASParameter{
				{
					Name: "aggregate", In: "query", Required: true,
					Description: desc,
					Schema:      &OASSchema{Type: "string"},
				},
			}, aggregateFilterParameter(m)...),
			Responses: map[string]OASResponse{
				"200": {
					Description: "The group rows.",
					Content: jsonContent(&OASSchema{
						Type: "object",
						Properties: map[string]*OASSchema{
							"data": {Type: "array", Items: groupRow},
						},
					}),
				},
				"400": errResponse(
					"Malformed ?aggregate=, an unknown op or operator, a field that is not " +
						"filterable/sortable, or a body sent instead of ?aggregate="),
				"504": errResponse("The aggregate query exceeded the configured timeout"),
			},
		},
	}
}

// aggregateFilterParameter reuses the list ?filter= parameter, whose conditions
// the aggregate folds into its own WHERE. Taking it from listParameters rather
// than restating it is deliberate: the two must describe the same thing, and
// they do that by being the same thing.
func aggregateFilterParameter(m *ModelMeta) []OASParameter {
	for _, p := range listParameters(m) {
		if p.Name == "filter" {
			p.Description = "Additional filter conditions, AND-ed into the aggregate " +
				"WHERE alongside the spec's own `where`. " + p.Description
			return []OASParameter{p}
		}
	}
	return nil
}

// exposedAggregateExprs lists the registered expressions a client may name,
// which is the Exposed ones alone — an unexposed expression is server-side only
// and naming it here would advertise a 400.
func exposedAggregateExprs(m *ModelMeta) []string {
	m.mu.RLock()
	defer m.mu.RUnlock()

	var out []string
	for name, ce := range m.aggExprs {
		if ce.exposed {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// buildRestorePath documents POST /{table}/{id}/restore
// (ModelConfig.RestoreEnabled on a soft-delete model).
func buildRestorePath(spec *OpenAPISpec, m *ModelMeta, itemPath, tag string, idParam OASParameter) {
	spec.Paths[itemPath+"/restore"] = PathItem{
		Post: &OASOperation{
			OperationID: "restore" + m.Name,
			Summary:     "Restore a soft-deleted " + m.Name,
			Description: "Clears the delete marker so the row is live again. It dispatches as " +
				"the update operation, so middleware registered for OpUpdate — auth, tenancy, " +
				"force filters, audit — governs it; use ctx.IsRestore() where the two must be " +
				"told apart. The request carries no body, and only the delete marker is " +
				"written: updated_at is left alone, so a restore does not masquerade as an " +
				"edit. Cascade is not undone — restoring a parent does not bring back children " +
				"an onDelete:cascade removed.",
			Tags:       []string{tag},
			Parameters: []OASParameter{idParam},
			Responses: map[string]OASResponse{
				"200": {
					Description: "The restored " + m.Name,
					Content:     jsonContent(ref(m.Name + "Response")),
				},
				"404": errResponse(m.Name + " not found, or not deleted — there is nothing to restore"),
				"501": errResponse("The configured database adapter cannot restore (it does not implement Restorer)"),
			},
		},
	}
}

// buildPresignUploadPath documents POST /{table}/{field}/upload-url, mounted for
// each mfx:"file,upload:presigned" field when storage is configured (R5).
//
// The path carries no {id} on purpose: the record need not exist, which is what
// lets a create-time file field use it. The response's `key` is what the
// completing create or update writes into the field.
func buildPresignUploadPath(spec *OpenAPISpec, m *ModelMeta, f FieldMeta, collectionPath, tag string) {
	jn := f.Tags.JSONName

	sizeDesc := "Byte count the client intends to send. Checked before anything is minted."
	if f.Tags.MaxSize > 0 {
		sizeDesc += fmt.Sprintf(" Must not exceed %s.", formatByteSize(f.Tags.MaxSize))
	}
	ctDesc := "Media type the client will send. It is bound into the signature, so the " +
		"upload cannot declare one type to obtain the URL and send another."
	if len(f.Tags.Accept) > 0 {
		ctDesc += " Accepted: " + strings.Join(f.Tags.Accept, ", ") + "."
	}

	spec.Paths[collectionPath+"/"+jn+"/upload-url"] = PathItem{
		Post: &OASOperation{
			OperationID: "presign" + m.Name + capitalize(jn) + "Upload",
			Summary:     "Mint a presigned upload for " + m.Name + "." + jn,
			Description: "Returns a short-lived authorisation to write one object straight to " +
				"storage, so the bytes never pass through the app. The authorisation covers " +
				"one key rather than one write: it stays valid until it expires, so treat " +
				"the object as rewritable by whoever holds it until then. Complete the upload by " +
				"sending the returned `key` in the " + jn + " field of a create or update. " +
				"The client never chooses the key: one that could would be able to aim its " +
				"upload at another record's object. The route carries no record id, so it " +
				"serves a create-time field as well as an update.",
			Tags: []string{tag},
			RequestBody: &OASRequestBody{
				Required:    true,
				Description: "What the client is about to upload",
				Content: jsonContent(&OASSchema{
					Type: "object",
					Properties: map[string]*OASSchema{
						"filename": {
							Type:        "string",
							Description: "Original filename. Sanitised into the storage key.",
						},
						"content_type": {Type: "string", Description: ctDesc},
						"size":         {Type: "integer", Format: "int64", Description: sizeDesc},
					},
					Required: []string{"filename", "content_type"},
				}),
			},
			Responses: map[string]OASResponse{
				"200": {
					Description: "The presigned upload authorisation",
					Content: jsonContent(&OASSchema{
						Type:       "object",
						Properties: map[string]*OASSchema{"data": presignedUploadSchema(spec)},
					}),
				},
				"413": errResponse("Declared size exceeds the field's max_size"),
				"415": errResponse("Declared content_type is not in the field's accept list"),
				"422": errResponse("filename or content_type missing"),
				"501": errResponse(
					"No storage is configured, or the backend cannot presign uploads"),
			},
		},
	}
}

// presignedUploadSchema returns the reusable PresignedUpload schema, registering
// it in components on first call. It mirrors the PresignedUpload struct.
func presignedUploadSchema(spec *OpenAPISpec) *OASSchema {
	if _, exists := spec.Components.Schemas["PresignedUpload"]; !exists {
		spec.Components.Schemas["PresignedUpload"] = &OASSchema{
			Type: "object",
			Properties: map[string]*OASSchema{
				"url": {Type: "string", Description: "Where the client sends the upload"},
				"method": {
					Type: "string",
					Description: "HTTP method to use — POST for an S3 POST-policy form, " +
						"PUT for a presigned PUT",
					Enum: stringsToAny([]string{"POST", "PUT"}),
				},
				"fields": {
					Type:        "object",
					Description: "POST-policy form values to send before the file, in order",
				},
				"headers": {
					Type:        "object",
					Description: "Headers the client must set verbatim (presigned PUT only)",
				},
				"key": {
					Type: "string",
					Description: "Storage key the object lands at — send this back in the " +
						"record's file field to complete the upload",
				},
				"expires_at": {
					Type: "string", Format: "date-time",
					Description: "When the authorisation stops working",
				},
				"max_size": {
					Type: "integer", Format: "int64",
					Description: "Size cap the signature pins, so a too-large file can be " +
						"failed before the upload is spent",
				},
			},
			Required: []string{"url", "method", "key", "expires_at"},
		}
	}
	return ref("PresignedUpload")
}

func capitalize(s string) string {
	if s == "" {
		return s
	}
	if s[0] >= 'a' && s[0] <= 'z' {
		return string(s[0]-32) + s[1:]
	}
	return s
}

// ── Parameter builders ────────────────────────────────────────────────────────

func listParameters(m *ModelMeta) []OASParameter {
	params := []OASParameter{
		{
			Name: "page", In: "query",
			Description: fmt.Sprintf("Page number (1-based, max %d)", maxPage),
			Schema: &OASSchema{Type: "integer", Minimum: float64ptr(1),
				Maximum: float64ptr(maxPage)},
		},
		{
			Name: "limit", In: "query",
			Description: "Items per page (max 200)",
			Schema:      &OASSchema{Type: "integer", Minimum: float64ptr(1), Maximum: float64ptr(200)},
		},
		{
			Name: "count", In: "query",
			Description: "Set false to skip the total-row count, which is a query over " +
				"the whole filtered set on every page. The response then omits " +
				"meta.total and meta.pages and carries meta.has_more instead. " +
				"Cannot be combined with ?cursor=, which never counts.",
			Schema: &OASSchema{Type: "boolean"},
		},
	}

	// Cursor (keyset) pagination — only for models that declare a cursor field.
	if m.CursorField != "" {
		params = append(params, OASParameter{
			Name: "cursor", In: "query",
			Description: "Opaque keyset-pagination token. Pass an empty value for the first " +
				"page, then the meta.next_cursor from each response to fetch the next. " +
				"Supersedes ?page; ordered by " + m.CursorField + " then id. " +
				"Add ?sort=" + m.CursorField + ":desc to walk in reverse.",
			Schema: &OASSchema{Type: "string"},
		})
	}

	// Full-text search parameter — only for models with mfx:"searchable" fields.
	if len(m.SearchFields) > 0 {
		searchable := filterableFields(m, func(f FieldMeta) bool { return f.Tags.Searchable })
		params = append(params, OASParameter{
			Name: "q", In: "query",
			Description: "Full-text search query. Matches with the database's native " +
				"ranking/stemming over searchable fields and orders results by relevance " +
				"(distinct from ?filter=). Searchable fields: " + strings.Join(searchable, ", ") +
				". Cannot be combined with ?cursor=.",
			Schema: &OASSchema{Type: "string"},
		})
	}

	// Sort parameter — list sortable fields
	sortable := filterableFields(m, func(f FieldMeta) bool { return f.Tags.Sortable || f.Tags.Filterable })
	if len(sortable) > 0 {
		params = append(params, OASParameter{
			Name: "sort", In: "query",
			Description: "Sort expression. Format: `field:asc` or `field:desc`. " +
				"Multiple sorts comma-separated. " +
				"Sortable fields: " + strings.Join(sortable, ", "),
			Schema: &OASSchema{Type: "string"},
		})
	}

	// Filter parameter — list filterable fields
	filterable := filterableFields(m, func(f FieldMeta) bool { return f.Tags.Filterable })
	nestedFilterable := buildNestedFilterDocs(m)
	if len(filterable) > 0 || len(nestedFilterable) > 0 {
		desc := "Filter expression. Format: `field:op:value`. " +
			"Repeatable (?filter=a:eq:1&filter=b:neq:2). " +
			"Use bracket-indexed keys to OR conditions within a group: " +
			"?filter[0]=status:eq:draft&filter[0]=status:eq:published combines as (draft OR published). " +
			"Different group indices are ANDed together. " +
			"Operators: " + filterOperatorList() + ". " +
			"like/ilike take a raw SQL pattern (% and _ are wildcards); contains/starts_with/ends_with " +
			"take a literal value (% and _ match themselves) and are case-insensitive. " +
			"has/not_has ask whether a JSON column holds a value and need the column tagged " +
			"json_array (element membership, e.g. tags:has:urgent) or json_object " +
			"(a key=value pair, e.g. meta:has:name=John). " +
			"The *_field operators take the name of another filterable column on the same model " +
			"holding the same kind of value (e.g. paid_amount:gte_field:amount_due), not a literal. " +
			"Filterable fields: " + strings.Join(filterable, ", ")
		if len(nestedFilterable) > 0 {
			desc += ". Nested: " + strings.Join(nestedFilterable, ", ")
		}
		falseVal := false
		params = append(params, OASParameter{
			Name: "filter", In: "query",
			Description: desc,
			Schema:      &OASSchema{Type: "array", Items: &OASSchema{Type: "string"}},
			Style:       "form",
			Explode:     &falseVal,
		})
	}

	// Include parameter — list includable relations
	if len(m.Relations) > 0 {
		params = append(params, includeParameter(m))
	}

	return params
}

func includeParameter(m *ModelMeta) OASParameter {
	keys := make([]string, 0, len(m.Relations))
	for _, r := range m.Relations {
		keys = append(keys, r.RelationKey)
	}
	return OASParameter{
		Name: "include", In: "query",
		Description: "Comma-separated relation keys to embed. Available: " + strings.Join(keys, ", "),
		Schema:      &OASSchema{Type: "string"},
	}
}

func filterableFields(m *ModelMeta, pred func(FieldMeta) bool) []string {
	var out []string
	for _, f := range m.Fields {
		if pred(f) && !f.Tags.Hidden && !f.Tags.Encrypted { // a query by an encrypted field is refused
			out = append(out, f.Tags.JSONName)
		}
	}
	sort.Strings(out)
	return out
}

func buildNestedFilterDocs(m *ModelMeta) []string {
	var out []string
	for _, rel := range m.Relations {
		if rel.Kind != BelongsTo {
			continue
		}
		out = append(out, rel.RelationKey+".{field}")
	}
	return out
}

// ── Envelope schemas ──────────────────────────────────────────────────────────

func listEnvelopeSchema(modelName string) *OASSchema {
	return &OASSchema{
		Type: "object",
		Properties: map[string]*OASSchema{
			"data": {
				Type:  "array",
				Items: ref(modelName),
			},
			// meta is one of three shapes, so every key is optional: an offset page
			// carries total/page/limit/pages, a cursor page carries
			// limit/next_cursor/has_more, and an offset page that sent ?count=false
			// carries page/limit/has_more.
			"meta": {
				Type: "object",
				Properties: map[string]*OASSchema{
					"total":       {Type: "integer"},
					"page":        {Type: "integer"},
					"limit":       {Type: "integer"},
					"pages":       {Type: "integer"},
					"has_more":    {Type: "boolean"},
					"next_cursor": {Type: "string"},
				},
			},
		},
	}
}

func singleEnvelopeSchema(modelName string) *OASSchema {
	return &OASSchema{
		Type: "object",
		Properties: map[string]*OASSchema{
			"data": ref(modelName),
		},
	}
}

// ── Type mapping ──────────────────────────────────────────────────────────────

type ObjectWithSchema interface {
	Schema() *OASSchema
}

// uninferableSchemaModel names one model and the published fields whose schema
// could not be inferred from their Go type.
type uninferableSchemaModel struct {
	name   string
	fields []string
}

// uninferableSchemaModels returns, in registry order, the models carrying a
// published field that the schema generator cannot describe.
//
// Such a field is no longer dropped — modelFieldSchema publishes it
// unconstrained — but an unconstrained schema is a worse contract than a real
// one, and only the model's author can supply the real one. Hidden fields and
// the id are excluded: neither is generated from its Go type.
func uninferableSchemaModels(reg RegistryAccessor) []uninferableSchemaModel {
	if reg == nil {
		return nil
	}
	var out []uninferableSchemaModel
	for _, m := range reg.All() {
		var fields []string
		for i := range m.Fields {
			f := &m.Fields[i]
			if f.Tags.Hidden || f.Tags.JSONName == "" || f.Tags.DBName == "id" {
				continue
			}
			if goTypeToSchema(f.Type) == nil {
				fields = append(fields, f.Tags.JSONName)
			}
		}
		if len(fields) > 0 {
			out = append(out, uninferableSchemaModel{name: m.Name, fields: fields})
		}
	}
	return out
}

// collectSchemaCoverageIssues reports a published field the generated spec
// cannot describe. Fatal only under Config.Strict; warnUninferableSchemas covers
// everyone else.
//
// The field used to be omitted from the spec altogether, with no signal — and
// omitted from the `required` list with it, so the spec denied a field the
// server demands (downstream report, ASKS.md issue 2). Adding a case for the
// type that prompted the report fixes that instance; this is what makes the next
// one say so instead of costing whoever generates a client a week of patching
// types by hand.
func collectSchemaCoverageIssues(reg RegistryAccessor, strict bool, issues *issueList) {
	if !strict {
		return
	}
	for _, m := range uninferableSchemaModels(reg) {
		issues.addStrict("openapi",
			"%s has field(s) %s whose Go type the schema generator cannot describe, so the "+
				"generated OpenAPI spec publishes them with no type constraint and a client "+
				"generated from it has no type for them. Give the field's type a Schema() "+
				"method (maniflex.ObjectWithSchema) to say what it serialises as",
			m.name, quoteJoin(m.fields))
	}
}

// warnUninferableSchemas logs once at boot what collectSchemaCoverageIssues only
// refuses under Strict.
//
// It reaches everyone because the cost is not paid by whoever reads startup
// errors: it lands on whoever generates a client from the spec, possibly in
// another team and certainly later.
func warnUninferableSchemas(reg RegistryAccessor, cfg *Config, l *slog.Logger) {
	if cfg != nil && cfg.Strict {
		return // already a startup error; a warning as well is just noise
	}
	for _, m := range uninferableSchemaModels(reg) {
		l.Warn("field(s) have no OpenAPI schema and are published with no type constraint; "+
			"a client generated from the spec has no type for them",
			slog.String("model", m.name),
			slog.String("fields", strings.Join(m.fields, ", ")),
			slog.String("hint", "give the field's type a Schema() method (maniflex.ObjectWithSchema)"))
	}
}

// quoteJoin renders names as a quoted, comma-separated list, so a field name
// that reads like prose still reads as a name.
func quoteJoin(names []string) string {
	quoted := make([]string, len(names))
	for i, n := range names {
		quoted[i] = strconv.Quote(n)
	}
	return strings.Join(quoted, ", ")
}

// modelFieldSchema returns the schema a model field is published with. It never
// returns nil.
//
// A field whose Go type nothing here recognises used to be skipped by the
// caller, which took it out of the spec entirely — and out of the `required`
// list with it, so the spec denied the existence of a field the server demands
// (downstream report, ASKS.md issue 2). Publishing it without a type constraint
// says less, but everything it says is true, and the field stays in the
// contract. collectSchemaCoverageIssues reports the model so the fallback is a
// prompt rather than a resting place.
func modelFieldSchema(f *FieldMeta) *OASSchema {
	if s := goTypeToSchema(f.Type); s != nil {
		return s
	}
	return &OASSchema{
		Description: "No schema could be inferred for this field's Go type. " +
			"Give the type a Schema() method (maniflex.ObjectWithSchema) to describe it.",
	}
}

// sliceItemsSchema renders a slice or array type, and reports whether t is one.
//
// A byte slice is the exception, and the reason this is not one line:
// encoding/json base64s it, so its JSON shape is a string and not an array. The
// existing reflectTypeSchema renders it as an array of integers — a payload no
// server ever sends — which is why both paths call this rather than one
// delegating to the other.
//
// An element type with no schema of its own leaves the array untyped rather than
// dropping it: "an array" is still true, and the caller reports the field.
func sliceItemsSchema(t reflect.Type) (*OASSchema, bool) {
	switch t.Kind() {
	case reflect.Slice, reflect.Array:
	default:
		return nil, false
	}
	if t.Elem().Kind() == reflect.Uint8 {
		return &OASSchema{Type: "string", Format: "byte"}, true
	}
	return &OASSchema{Type: "array", Items: goTypeToSchema(t.Elem())}, true
}

func implements(t reflect.Type, iface reflect.Type) bool {
	return t.Implements(iface) || reflect.PointerTo(t).Implements(iface)
}

// goTypeToSchema converts a reflect.Type to an OASSchema.
// Returns nil for types that have no sensible JSON representation.
func goTypeToSchema(t reflect.Type) *OASSchema {
	isPtr := t.Kind() == reflect.Pointer
	if isPtr {
		t = t.Elem()
	}
	// A nil slice marshals to null, exactly as a nil pointer does, so it carries
	// the same nullability. reflect.Array is excluded: [4]int cannot be nil.
	isSlice := t.Kind() == reflect.Slice

	var s *OASSchema

	if implements(t, reflect.TypeFor[ObjectWithSchema]()) {
		s = reflect.New(t).Interface().(ObjectWithSchema).Schema()
	} else if t == reflect.TypeOf(time.Time{}) {
		s = &OASSchema{Type: "string", Format: "date-time"}
	} else if t.Kind() == reflect.Map && t.Key().Kind() == reflect.String {
		// map[string]unknown
		s = &OASSchema{Type: "object"}
	} else if items, ok := sliceItemsSchema(t); ok {
		s = items
	} else {
		switch t.Kind() {
		case reflect.String:
			s = &OASSchema{Type: "string"}
		case reflect.Bool:
			s = &OASSchema{Type: "boolean"}
		case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32:
			s = &OASSchema{Type: "integer", Format: "int32"}
		case reflect.Int64:
			s = &OASSchema{Type: "integer", Format: "int64"}
		case reflect.Float32:
			s = &OASSchema{Type: "number", Format: "float"}
		case reflect.Float64:
			s = &OASSchema{Type: "number", Format: "double"}
		case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
			s = &OASSchema{Type: "integer", Minimum: float64ptr(0)}
		default:
			return nil
		}
	}

	if isPtr || isSlice {
		// Copied first: a type's ObjectWithSchema.Schema() may hand back a
		// shared value, and nullable rewrites Type in place — the same
		// precaution reflectTypeSchema takes.
		s = nullable(copySchema(s))
	}
	return s
}

// ── Small helpers ─────────────────────────────────────────────────────────────

func copySchema(s *OASSchema) *OASSchema {
	if s == nil {
		return nil
	}
	cp := *s
	// Deep-copy type slice if present
	if arr, ok := s.Type.([]string); ok {
		cp2 := make([]string, len(arr))
		copy(cp2, arr)
		cp.Type = cp2
	}
	return &cp
}

func jsonContent(s *OASSchema) map[string]OASMediaType {
	return map[string]OASMediaType{"application/json": {Schema: s}}
}

func errResponse(desc string) OASResponse {
	return OASResponse{
		Description: desc,
		Content: jsonContent(&OASSchema{
			Type: "object",
			Properties: map[string]*OASSchema{
				"error": {
					Type: "object",
					Properties: map[string]*OASSchema{
						"code":    {Type: "string"},
						"message": {Type: "string"},
						"details": {Type: "object"},
					},
				},
			},
		}),
	}
}

func stringsToAny(ss []string) []any {
	out := make([]any, len(ss))
	for i, s := range ss {
		out[i] = s
	}
	return out
}

func float64ptr(f float64) *float64 { return &f }

// ── File upload helpers ──────────────────────────────────────────────────────

// withMultipartContent adds a multipart/form-data media type alongside the
// existing application/json content. File fields are declared as binary with
// per-part encoding entries so tooling knows which parts carry file bytes.
func withMultipartContent(
	content map[string]OASMediaType,
	spec *OpenAPISpec,
	m *ModelMeta,
	suffix string, // "Create" or "Update"
) map[string]OASMediaType {
	schemaName := m.Name + suffix + "Multipart"

	// Copy properties and required list from the base JSON schema.
	props := make(map[string]*OASSchema)
	var required []string
	if base, ok := spec.Components.Schemas[m.Name+suffix]; ok {
		for k, v := range base.Properties {
			props[k] = v
		}
		required = append(required, base.Required...)
	}

	// Override file fields: binary format in schema + encoding entry.
	encoding := make(map[string]OASEncoding)
	for _, f := range m.FileFields() {
		// A key list is not carried as multipart bytes — multipart holds one
		// file per field. It keeps its array-of-keys schema in the form body.
		if f.IsFileList() {
			continue
		}
		jn := f.Tags.JSONName
		// Only fields the base schema kept. It has already applied this
		// operation's readonly/hidden/immutable rules, so deferring to it means
		// the form body cannot offer a part the server will refuse — and cannot
		// drift from the JSON rules later, which is how it came to advertise
		// uploads to readonly file fields in the first place (audit MS-3).
		if _, offered := props[jn]; !offered {
			continue
		}
		props[jn] = &OASSchema{
			Type:        "string",
			Format:      "binary",
			Description: fileFieldDescription(f),
		}
		enc := OASEncoding{ContentType: "application/octet-stream"}
		if len(f.Tags.Accept) == 1 && !strings.Contains(f.Tags.Accept[0], "*") {
			// Single concrete MIME — use it directly.
			enc.ContentType = f.Tags.Accept[0]
		} else if len(f.Tags.Accept) > 0 {
			enc.ContentType = strings.Join(f.Tags.Accept, ", ")
		}
		encoding[jn] = enc
	}

	spec.Components.Schemas[schemaName] = &OASSchema{
		Type:       "object",
		Properties: props,
		Required:   required,
	}

	content["multipart/form-data"] = OASMediaType{
		Schema:   ref(schemaName),
		Encoding: encoding,
	}
	return content
}

// fileMetaSchema returns the reusable schema for a FileMeta response object,
// registering it in spec.Components.Schemas["FileMeta"] on first call.
func fileMetaSchema(spec *OpenAPISpec) *OASSchema {
	if _, exists := spec.Components.Schemas["FileMeta"]; !exists {
		spec.Components.Schemas["FileMeta"] = &OASSchema{
			Type: "object",
			Properties: map[string]*OASSchema{
				"key":          {Type: "string", Description: "Storage key — pass this to GET/DELETE /files/{key}"},
				"content_type": {Type: "string", Description: "MIME type of the stored file"},
				"size":         {Type: "integer", Format: "int64", Description: "File size in bytes"},
				"filename":     {Type: "string", Description: "Original filename supplied by the client"},
			},
		}
	}
	return ref("FileMeta")
}

// fileFieldDescription builds a concise description for a Server:"file" field,
// including max_size and accept constraints when present.
func fileFieldDescription(f FieldMeta) string {
	desc := "Storage key for an uploaded file"
	if f.Tags.MaxSize > 0 {
		desc += fmt.Sprintf(" (max %s)", formatByteSize(f.Tags.MaxSize))
	}
	if len(f.Tags.Accept) > 0 {
		desc += fmt.Sprintf("; accepted types: %s", strings.Join(f.Tags.Accept, ", "))
	}
	return desc
}

// buildFileEndpointPaths adds OpenAPI documentation for the standalone
// POST /files, GET /files/{key}, and DELETE /files/{key} endpoints.
func buildFileEndpointPaths(spec *OpenAPISpec) {
	spec.Tags = append(spec.Tags, OpenAPITag{
		Name:        "Files",
		Description: "Standalone file upload, download, and deletion",
	})

	keyParam := OASParameter{
		Name:        "key",
		In:          "path",
		Required:    true,
		Description: "Storage key of the file (returned by upload)",
		Schema:      &OASSchema{Type: "string"},
	}

	// POST /files
	spec.Paths["/files"] = PathItem{
		Post: &OASOperation{
			OperationID: "uploadFile",
			Summary:     "Upload a file",
			Tags:        []string{"Files"},
			RequestBody: &OASRequestBody{
				Required: true,
				Content: map[string]OASMediaType{
					"multipart/form-data": {
						Schema: &OASSchema{
							Type: "object",
							Properties: map[string]*OASSchema{
								"file": {Type: "string", Format: "binary", Description: "The file to upload"},
							},
							Required: []string{"file"},
						},
					},
				},
			},
			Responses: map[string]OASResponse{
				"201": {
					Description: "File uploaded successfully",
					Content: jsonContent(&OASSchema{
						Type: "object",
						Properties: map[string]*OASSchema{
							"data": fileMetaSchema(spec),
						},
					}),
				},
				"400": errResponse("Invalid multipart request"),
			},
		},
	}

	// GET + DELETE /files/{key}
	spec.Paths["/files/{key}"] = PathItem{
		Get: &OASOperation{
			OperationID: "getFile",
			Summary:     "Download a file by key",
			Tags:        []string{"Files"},
			Parameters:  []OASParameter{keyParam},
			Responses: map[string]OASResponse{
				"200": {Description: "File content (Content-Type set from stored metadata)"},
				"404": errResponse("File not found"),
			},
		},
		Delete: &OASOperation{
			OperationID: "deleteFile",
			Summary:     "Delete a file by key",
			Tags:        []string{"Files"},
			Parameters:  []OASParameter{keyParam},
			Responses: map[string]OASResponse{
				"204": {Description: "File deleted"},
				"404": errResponse("File not found"),
			},
		},
	}
}

// ── Action path generation ────────────────────────────────────────────────────

// buildActionResponses converts the caller-supplied map[int]*OASSchema into the
// map[string]OASResponse that OASOperation expects.
//
// When responses is nil the default set is returned so existing actions that
// omit the field get sensible fallback docs without any change.
//
// A nil schema for a given status means no response body (e.g. 204 No Content).
func buildActionResponses(responses map[int]*OASSchema) map[string]OASResponse {
	if responses == nil {
		return map[string]OASResponse{
			"200": {Description: "OK"},
			"400": errResponse("Bad request"),
			"401": errResponse("Unauthorized"),
			"403": errResponse("Forbidden"),
			"500": errResponse("Internal server error"),
		}
	}
	out := make(map[string]OASResponse, len(responses))
	for code, schema := range responses {
		desc := http.StatusText(code)
		if desc == "" {
			desc = fmt.Sprintf("HTTP %d", code)
		}
		r := OASResponse{Description: desc}
		if schema != nil {
			r.Content = jsonContent(schema)
		}
		out[fmt.Sprintf("%d", code)] = r
	}
	return out
}

func buildActionPaths(spec *OpenAPISpec, actions []ActionConfig) {
	// Declare the default "Actions" tag at the document level when any action
	// relies on it, so Swagger UI can render a described group and strict OAS
	// validators don't flag an undeclared tag.
	if anyActionUsesDefaultTag(actions) && !specHasTag(spec, "Actions") {
		spec.Tags = append(spec.Tags, OpenAPITag{
			Name:        "Actions",
			Description: "Custom action endpoints",
		})
	}

	for _, a := range actions {
		tags := a.Tags
		if len(tags) == 0 {
			tags = []string{"Actions"}
		}

		// Path params are always auto-extracted; query params from the
		// optional OpenAPI block are appended after them.
		params := extractPathParams(a.Path)
		params = append(params, actionQueryParams(a.OpenAPI.QueryParams)...)

		// Request body: the inline RequestBody wins; otherwise reflect the
		// OpenAPI.RequestSchema struct into an application/json body.
		reqBody := a.RequestBody
		if reqBody == nil {
			if s := reflectSchema(a.OpenAPI.RequestSchema); s != nil {
				reqBody = JSONRequestBody(s)
			}
		}

		// Responses: the inline Responses map wins; otherwise start from the
		// default set and fold in the reflected OpenAPI.ResponseSchema as the
		// success response.
		responses := buildActionResponses(a.Responses)
		if a.Responses == nil {
			if s := reflectSchema(a.OpenAPI.ResponseSchema); s != nil {
				responses = withSuccessResponse(responses, a.OpenAPI.ResponseStatus, s)
			}
		}

		op := &OASOperation{
			OperationID: actionOperationID(a.Method, a.Path),
			Summary:     a.Summary,
			Description: a.OpenAPI.Description,
			Deprecated:  a.Deprecated,
			Tags:        tags,
			Parameters:  params,
			RequestBody: reqBody,
			Responses:   responses,
			Security:    a.OpenAPI.Security,
		}

		// Model paths in buildModelPaths are stored relative to the server URL
		// (which already carries cfg.PathPrefix); actions must match so every
		// path resolves against the same base. Prefixing here would double it
		// (e.g. /api/api/...).
		specPath := a.Path
		item := spec.Paths[specPath]
		switch strings.ToUpper(a.Method) {
		case "GET":
			item.Get = op
		case "POST":
			item.Post = op
		case "PATCH":
			item.Patch = op
		case "PUT":
			item.Put = op
		case "DELETE":
			item.Delete = op
		}
		spec.Paths[specPath] = item
	}
}

// buildGlobalSearchPath documents the built-in cross-model search endpoint
// (Server.EnableGlobalSearch) under cfg.Path: a GET taking q/limit/models query
// params and returning the merged {"data": [{model, id, snippet, score}]} list.
func buildGlobalSearchPath(spec *OpenAPISpec, cfg *GlobalSearchConfig, reg RegistryAccessor) {
	if !specHasTag(spec, "Search") {
		spec.Tags = append(spec.Tags, OpenAPITag{
			Name:        "Search",
			Description: "Cross-model full-text search",
		})
	}

	var names []string
	for _, m := range reg.All() {
		if m.Config.GlobalSearchable && len(m.SearchFields) > 0 {
			names = append(names, m.Name)
		}
	}
	allowed := strings.Join(names, ", ")

	resultSchema := &OASSchema{
		Type: "object",
		Properties: map[string]*OASSchema{
			"model":   {Type: "string"},
			"id":      {Type: "string"},
			"snippet": {Type: "string"},
			"score":   {Type: "number"},
		},
	}
	bodySchema := &OASSchema{
		Type: "object",
		Properties: map[string]*OASSchema{
			"data": {Type: "array", Items: resultSchema},
		},
	}

	op := &OASOperation{
		OperationID: "globalSearch",
		Summary:     "Cross-model full-text search",
		Description: "Searches every GlobalSearchable model and returns merged, " +
			"relevance-ranked hits. Searchable models: " + allowed + ".",
		Tags: []string{"Search"},
		Parameters: []OASParameter{
			{
				Name: "q", In: "query", Required: true,
				Description: "Full-text search query (required).",
				Schema:      &OASSchema{Type: "string"},
			},
			{
				Name: "limit", In: "query",
				Description: fmt.Sprintf("Maximum merged results (default %d, max %d).",
					cfg.DefaultLimit, cfg.MaxLimit),
				Schema: &OASSchema{Type: "integer", Minimum: float64ptr(0)},
			},
			{
				Name: "models", In: "query",
				Description: "Comma-separated subset of models to search (default: all). " +
					"Allowed: " + allowed + ".",
				Schema: &OASSchema{Type: "string"},
			},
		},
		Responses: map[string]OASResponse{
			"200": {
				Description: "Merged, relevance-ranked search hits.",
				Content: map[string]OASMediaType{
					"application/json": {Schema: bodySchema},
				},
			},
			"400": {Description: "Missing ?q=, invalid ?limit=, or unknown/unexposed ?models= entry."},
		},
	}

	item := spec.Paths[cfg.Path]
	item.Get = op
	spec.Paths[cfg.Path] = item
}

// anyActionUsesDefaultTag reports whether at least one action has no explicit
// Tags and will therefore fall back to the synthetic "Actions" tag.
func anyActionUsesDefaultTag(actions []ActionConfig) bool {
	for _, a := range actions {
		if len(a.Tags) == 0 {
			return true
		}
	}
	return false
}

// specHasTag reports whether spec already declares a top-level tag named name.
func specHasTag(spec *OpenAPISpec, name string) bool {
	for _, t := range spec.Tags {
		if t.Name == name {
			return true
		}
	}
	return false
}

// actionQueryParams returns an action's declared parameters with In defaulted
// to "query" where it was left empty.
//
// OpenAPI requires `in`, and ActionOpenAPI.QueryParams is named for the answer
// it expects, so writing the field out was easy to read as sufficient. Emitting
// the empty string then produced a document validators reject and generators
// mishandle — a whole spec broken by one omitted field, with nothing to warn the
// author. An explicit "header" or "cookie" is left alone.
//
// The entries are copied rather than defaulted in place: the generator runs per
// request against a shared ActionConfig, so writing back into the caller's slice
// would race concurrent document requests.
func actionQueryParams(declared []OASParameter) []OASParameter {
	if len(declared) == 0 {
		return nil
	}
	out := make([]OASParameter, 0, len(declared))
	for _, p := range declared {
		if p.In == "" {
			p.In = "query"
		}
		out = append(out, p)
	}
	return out
}

// extractPathParams returns OASParameter entries for every {param} segment
// in a chi-style path. E.g. "/appointments/{id}/cancel" → [{id, path, required}].
func extractPathParams(path string) []OASParameter {
	var params []OASParameter
	for _, seg := range strings.Split(path, "/") {
		if strings.HasPrefix(seg, "{") && strings.HasSuffix(seg, "}") {
			params = append(params, OASParameter{
				Name:     seg[1 : len(seg)-1],
				In:       "path",
				Required: true,
				Schema:   &OASSchema{Type: "string"},
			})
		}
	}
	return params
}

// actionOperationID converts a method+path into a camelCase operationId.
// "POST /appointments/{id}/cancel" → "postAppointmentsIdCancel"
func actionOperationID(method, path string) string {
	parts := strings.FieldsFunc(
		strings.ToLower(method+"_"+path),
		func(r rune) bool { return r == '/' || r == '{' || r == '}' || r == '-' || r == '_' },
	)
	if len(parts) == 0 {
		return strings.ToLower(method)
	}
	result := parts[0]
	for _, p := range parts[1:] {
		if len(p) > 0 {
			result += strings.ToUpper(p[:1]) + p[1:]
		}
	}
	return result
}

// formatByteSize converts bytes to a human-readable string for documentation.
func formatByteSize(b int64) string {
	switch {
	case b >= 1<<30:
		return fmt.Sprintf("%dGB", b/(1<<30))
	case b >= 1<<20:
		return fmt.Sprintf("%dMB", b/(1<<20))
	case b >= 1<<10:
		return fmt.Sprintf("%dKB", b/(1<<10))
	default:
		return fmt.Sprintf("%dB", b)
	}
}

// ── Struct → schema reflection (action OpenAPI, 10.8) ─────────────────────────

// withSuccessResponse folds a reflected response schema into an action's
// response set as the success response. status defaults to 200 when zero; a
// non-200 success status replaces the default "200" entry so the spec does not
// carry a redundant empty 200 response alongside the documented one.
func withSuccessResponse(responses map[string]OASResponse, status int, schema *OASSchema) map[string]OASResponse {
	if status == 0 {
		status = http.StatusOK
	}
	if status != http.StatusOK {
		delete(responses, fmt.Sprintf("%d", http.StatusOK))
	}
	desc := http.StatusText(status)
	if desc == "" {
		desc = fmt.Sprintf("HTTP %d", status)
	}
	responses[fmt.Sprintf("%d", status)] = OASResponse{
		Description: desc,
		Content:     jsonContent(schema),
	}
	return responses
}

// reflectSchema converts a Go value, pointer, or reflect.Type into an OASSchema
// using the same json + mfx tag conventions as model fields. It returns nil for
// a nil input or a type with no JSON representation. This lets actions document
// their request/response bodies from plain Go structs instead of hand-written
// *OASSchema values.
func reflectSchema(v any) *OASSchema {
	if v == nil {
		return nil
	}
	rt, ok := v.(reflect.Type)
	if !ok {
		rt = reflect.TypeOf(v)
	}
	return reflectTypeSchema(rt, 0)
}

// maxReflectSchemaDepth bounds recursion so self-referential structs cannot
// produce an infinitely nested schema.
const maxReflectSchemaDepth = 10

// reflectTypeSchema builds the schema for rt, recording that it was a pointer
// so the result can be marked nullable.
//
// It used to strip the pointer on its first line and never note it, so every
// pointer field in an action's request or response body was published as its
// element type: *int64 became {"type":"integer"} while a nil one serialises as
// null. The model path has always recorded it (see goTypeToSchema), so the two
// descriptions of one Go type disagreed — reported downstream against v0.5.0
// with a whole spec's worth of evidence (todo/ASKS.md issue 3).
//
// depth 0 is exempt: that is the body itself, and ActionConfig.RequestSchema
// documents value, pointer and reflect.Type as interchangeable ways to name a
// type, so &Body{} there means "this type", not "the body may be null".
func reflectTypeSchema(rt reflect.Type, depth int) *OASSchema {
	isPtr := false
	for rt != nil && rt.Kind() == reflect.Ptr {
		isPtr = true
		rt = rt.Elem()
	}
	if rt == nil {
		return nil
	}
	isSlice := rt.Kind() == reflect.Slice
	s := reflectDerefTypeSchema(rt, depth)
	if (isPtr || isSlice) && depth > 0 && s != nil {
		// Copied first: a type's ObjectWithSchema.Schema() may hand back a
		// shared value, and nullable rewrites Type in place.
		s = nullable(copySchema(s))
	}
	return s
}

// reflectDerefTypeSchema builds the schema for an already-dereferenced type.
func reflectDerefTypeSchema(rt reflect.Type, depth int) *OASSchema {
	if rt == reflect.TypeOf(time.Time{}) {
		return goTypeToSchema(rt)
	}
	switch rt.Kind() {
	case reflect.Struct:
		if depth >= maxReflectSchemaDepth {
			return &OASSchema{Type: "object"}
		}
		return reflectStructSchema(rt, depth)
	case reflect.Slice, reflect.Array:
		// A byte slice is a base64 string, not an array — the same rule the model
		// path applies, shared so the two cannot describe one Go type differently.
		if rt.Elem().Kind() == reflect.Uint8 {
			return &OASSchema{Type: "string", Format: "byte"}
		}
		items := reflectTypeSchema(rt.Elem(), depth+1)
		if items == nil {
			return nil
		}
		return &OASSchema{Type: "array", Items: items}
	case reflect.Map:
		allow := true
		return &OASSchema{Type: "object", AdditionalProperties: &allow}
	default:
		return goTypeToSchema(rt)
	}
}

func reflectStructSchema(rt reflect.Type, depth int) *OASSchema {
	out := &OASSchema{Type: "object", Properties: make(map[string]*OASSchema)}
	var required []string

	for i := 0; i < rt.NumField(); i++ {
		sf := rt.Field(i)
		if !sf.IsExported() {
			continue
		}
		tags := parseFieldTags(sf)
		if tags.Ignore || tags.Hidden {
			continue
		}

		// Anonymous embedded struct with no json name: promote its fields,
		// matching Go's own JSON-encoding behaviour for embedded structs.
		if sf.Anonymous && sf.Tag.Get("json") == "" {
			et := sf.Type
			for et.Kind() == reflect.Ptr {
				et = et.Elem()
			}
			if et.Kind() == reflect.Struct && et != reflect.TypeOf(time.Time{}) {
				if sub := reflectTypeSchema(et, depth+1); sub != nil {
					for k, v := range sub.Properties {
						out.Properties[k] = v
					}
					required = append(required, sub.Required...)
				}
				continue
			}
		}

		// A nil pointer under json omitempty is left out of the object entirely
		// rather than written as null, so reflect the element type: the field is
		// absent, not nullable. Declaring it nullable would tell clients to
		// handle a null this server never sends — the mirror of the bug above,
		// and just as wrong. Exactly one level of pointer: with **T a non-nil
		// outer pointing at a nil inner does serialise as null.
		//
		// Only the action path does this. Model responses are built from
		// map[string]any, where the json tag never reaches the encoder and a nil
		// value emits "key": null, so goTypeToSchema is right to wrap every
		// pointer. The two paths differ here on purpose.
		ft := sf.Type
		if tags.OmitEmpty && ft.Kind() == reflect.Ptr {
			ft = ft.Elem()
		}
		schema := reflectTypeSchema(ft, depth+1)
		if tags.OmitEmpty && ft.Kind() == reflect.Slice {
			// Same reasoning one level up, by a different route: a pointer can
			// be stripped to its element type, a slice cannot, so the wrap is
			// bypassed instead. An empty slice under omitempty is left out of
			// the object rather than written as null.
			schema = reflectDerefTypeSchema(ft, depth+1)
		}
		if schema == nil {
			continue
		}
		applyConstraintTags(schema, tags)
		out.Properties[tags.JSONName] = schema
		if tags.Required {
			required = append(required, tags.JSONName)
		}
	}

	sort.Strings(required)
	out.Required = required
	return out
}

// applyConstraintTags copies the validation/visibility directives shared by all
// mfx-tagged fields onto a freshly built schema.
func applyConstraintTags(s *OASSchema, t FieldTags) {
	if len(t.Enum) > 0 {
		s.Enum = stringsToAny(t.Enum)
	}
	if t.Min != nil {
		s.Minimum = t.Min
	}
	if t.Max != nil {
		s.Maximum = t.Max
	}
	if t.Readonly || t.Immutable {
		s.ReadOnly = true
	}
	if t.WriteOnly {
		s.WriteOnly = true
	}
}

// schemaIsArray reports whether s describes an array, nullable or not.
//
// OASSchema.Type is the string "array" for a plain one and the slice
// ["array","null"] once nullable() has wrapped it, so a bare == comparison
// silently stops matching the moment a type gains nullability. That is not
// hypothetical: it is how a list's maxlen: momentarily became a maxLength: —
// a string bound on an array — when nil slices were made nullable.
func schemaIsArray(s *OASSchema) bool {
	switch v := s.Type.(type) {
	case string:
		return v == "array"
	case []string:
		for _, t := range v {
			if t == "array" {
				return true
			}
		}
	}
	return false
}

// applyFieldValidation copies a field's declared constraints onto its schema.
//
// The three body schemas (full, create, update) each carry the same
// constraints, and they drifted apart the moment one of them gained a case the
// others did not — so they share this instead.
//
// Numeric and length bounds land in different keywords, and which pair applies
// is settled at registration: rejectMisplacedBounds refuses min:/max: on
// anything but a number and minlen:/maxlen: on anything but a string or list,
// so a field can never reach here carrying a bound its schema has no word for.
func applyFieldValidation(s *OASSchema, f FieldMeta) {
	if len(f.Tags.Enum) > 0 {
		s.Enum = stringsToAny(f.Tags.Enum)
	}
	if f.Tags.Min != nil {
		s.Minimum = f.Tags.Min
	}
	if f.Tags.Max != nil {
		s.Maximum = f.Tags.Max
	}
	if schemaIsArray(s) {
		s.MinItems = f.Tags.MinLen
		s.MaxItems = f.Tags.MaxLen
		return
	}
	s.MinLength = f.Tags.MinLen
	s.MaxLength = f.Tags.MaxLen
}
