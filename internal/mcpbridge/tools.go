package mcpbridge

import (
	"fmt"
	"strings"
)

type operation struct {
	Name, Method, Path, Hint string
	ReadOnly                 bool
}

const household = "/households/{householdID}"

var operations = []operation{
	{"get_context", "GET", "/me", "Start here. Returns your identity, households, roles, timezones, and units. Read upkeepd://guide before writes.", true},
	{"get_agenda", "GET", "/agenda", "Read dated occurrences and unscheduled tasks across your households. Use occurrence IDs for completion and snooze.", true},
	{"list_assets", "GET", household + "/assets", "Find assets before creating one. Names are not unique.", true},
	{"get_asset", "GET", household + "/assets/{assetID}", "Read an asset, its children, tasks, meters, attachments, and delete impact before editing.", true},
	{"create_asset", "POST", household + "/assets", "Read installed asset types first. Use an existing type ID and its declared attribute keys.", false},
	{"replace_asset", "PUT", household + "/assets/{assetID}", "Full replacement. Read first and preserve parent_id, notes, all attributes including former values, and archived state.", false},
	{"delete_asset", "DELETE", household + "/assets/{assetID}", "Permanent deletion. Read delete impact first. Requires household admin. Use confirm_name only after the user authorizes that loss.", false},
	{"list_asset_types", "GET", household + "/asset-types", "Read field types, required fields, and allowed select values. These definitions belong to this household.", true},
	{"list_asset_type_catalog", "GET", household + "/asset-type-catalog", "Find optional built-in types. Listing does not install them.", true},
	{"install_asset_type", "PUT", household + "/asset-type-catalog/{catalogSlug}", "Install a catalog type into the household. Requires household admin. Use its returned ID for assets.", false},
	{"list_task_categories", "GET", household + "/task-categories", "Task categories group work. They do not define asset fields.", true},
	{"list_tasks", "GET", household + "/tasks", "Find tasks before creating one. Pass archived=true when looking for archived work.", true},
	{"get_task", "GET", household + "/tasks/{taskID}", "Read task details, stored schedule revision, meter conditions, and occurrences. Stored schedule fields are not a write payload.", true},
	{"create_task", "POST", household + "/tasks", "Create a task with a Schedule body. Choose unscheduled with all_day=true for work with no date. Preview recurring schedules first.", false},
	{"update_task", "PATCH", household + "/tasks/{taskID}", "Update task details. Omitted fields stay unchanged. Use replace_task_schedule for dates and recurrence.", false},
	{"replace_task_schedule", "PUT", household + "/tasks/{taskID}/schedule", "Replaces the whole schedule and supersedes unresolved occurrences. Preview first. Re-read occurrence IDs afterward.", false},
	{"delete_task", "DELETE", household + "/tasks/{taskID}", "Permanent task deletion. Prefer update_task with archived=true when the user wants to keep history.", false},
	{"preview_schedule", "POST", household + "/schedule/preview", "Calculate dates without saving. Send Schedule directly as body, not nested under schedule.", true},
	{"complete_occurrence", "POST", household + "/occurrences/{occurrenceID}/complete", "Record work actually done. Use an occurrence ID, not a task ID. Read the task afterward to confirm the next occurrence.", false},
	{"skip_occurrence", "POST", household + "/occurrences/{occurrenceID}/skip", "Skip this occurrence without recording completed work. Read the task afterward to confirm the next occurrence.", false},
	{"snooze_occurrence", "POST", household + "/occurrences/{occurrenceID}/snooze", "Hide the occurrence from the agenda until a date. This does not replace the recurring schedule.", false},
	{"list_meters", "GET", household + "/meters", "Read meters, units, and asset IDs before recording readings or scheduling maintenance by usage.", true},
	{"create_meter", "POST", household + "/meters", "Create a meter belonging to an existing asset. Choose the unit and whether readings are cumulative.", false},
	{"list_meter_readings", "GET", household + "/meters/{meterID}/readings", "Read recent values before recording a reading. Use the meter's existing unit.", true},
	{"record_meter_reading", "POST", household + "/meters/{meterID}/readings", "Record an observed value. Do not guess values or confirm a counter reset without evidence.", false},
	{"list_task_templates", "GET", "/templates", "Discover built-in task templates and whether each requires an asset.", true},
	{"apply_task_template", "POST", household + "/templates/apply", "Creates a task from a template. Read the template and check for existing tasks first.", false},
}

func object(value any) map[string]any {
	m, _ := value.(map[string]any)
	return m
}

func expand(doc map[string]any, value any, depth int) (any, error) {
	if depth > 40 {
		return nil, fmt.Errorf("OpenAPI schema reference depth exceeded")
	}
	switch v := value.(type) {
	case map[string]any:
		if ref, ok := v["$ref"].(string); ok {
			if !strings.HasPrefix(ref, "#/") {
				return nil, fmt.Errorf("external schema reference is not supported")
			}
			var target any = doc
			for _, part := range strings.Split(strings.TrimPrefix(ref, "#/"), "/") {
				target = object(target)[strings.ReplaceAll(strings.ReplaceAll(part, "~1", "/"), "~0", "~")]
			}
			if target == nil {
				return nil, fmt.Errorf("missing schema reference %s", ref)
			}
			return expand(doc, target, depth+1)
		}
		out := map[string]any{}
		for key, item := range v {
			if key == "nullable" {
				continue
			}
			next, err := expand(doc, item, depth+1)
			if err != nil {
				return nil, err
			}
			out[key] = next
		}
		if v["nullable"] == true {
			return map[string]any{"anyOf": []any{out, map[string]any{"type": "null"}}}, nil
		}
		return out, nil
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			next, err := expand(doc, item, depth+1)
			if err != nil {
				return nil, err
			}
			out[i] = next
		}
		return out, nil
	default:
		return value, nil
	}
}

type parameter struct{ Name, Argument, Location string }

func inputSchema(doc map[string]any, op operation) (map[string]any, []parameter, error) {
	path := object(object(doc["paths"])[op.Path])
	method := object(path[strings.ToLower(op.Method)])
	if method == nil {
		return nil, nil, fmt.Errorf("missing OpenAPI operation %s %s", op.Method, op.Path)
	}
	props := map[string]any{}
	required := []string{}
	params := []parameter{}
	for _, source := range []map[string]any{path, method} {
		items, _ := source["parameters"].([]any)
		for _, raw := range items {
			expanded, err := expand(doc, raw, 0)
			if err != nil {
				return nil, nil, err
			}
			p := object(expanded)
			name, _ := p["name"].(string)
			where, _ := p["in"].(string)
			if where != "path" && where != "query" {
				return nil, nil, fmt.Errorf("unsupported parameter location %s", where)
			}
			argument := strings.ReplaceAll(strings.ReplaceAll(name, "ID", "_id"), "Slug", "_slug")
			props[argument] = p["schema"]
			params = append(params, parameter{name, argument, where})
			if p["required"] == true {
				required = append(required, argument)
			}
		}
	}
	if body := object(method["requestBody"]); body != nil {
		schema := object(object(body["content"])["application/json"])["schema"]
		if schema == nil {
			return nil, nil, fmt.Errorf("operation requires an unsupported body")
		}
		expanded, err := expand(doc, schema, 0)
		if err != nil {
			return nil, nil, err
		}
		props["body"] = expanded
		if body["required"] == true {
			required = append(required, "body")
		}
	}
	return map[string]any{"type": "object", "properties": props, "required": required, "additionalProperties": false}, params, nil
}
