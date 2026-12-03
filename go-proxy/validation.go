package main

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/google/uuid"
)

var guidHex = regexp.MustCompile("^[0-9a-fA-F]{32}$")
var logDate = regexp.MustCompile("^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}$")

func reference(v any) error {
	data, ok := v.(map[string]any)
	if !ok || data["_objectRef"] != true {
		return errors.New("expected an object reference")
	}
	s, _ := data["УникальныйИдентификатор"].(string)
	u, err := uuid.Parse(s)
	if err != nil || !strings.EqualFold(u.String(), s) {
		return errors.New("invalid object UUID")
	}
	typ, _ := data["ТипОбъекта"].(string)
	if strings.TrimSpace(typ) == "" {
		return errors.New("missing object type")
	}
	return nil
}
func navigation(s string, external bool) error {
	path, params, found := strings.Cut(s, "?")
	if !strings.HasPrefix(path, "e1cib/data/") || !found {
		return errors.New("invalid navigation link")
	}
	if external && strings.HasPrefix(strings.ToLower(path), "e1cib/data/внешнийисточникданных.") {
		parts := strings.Split(strings.TrimPrefix(path, "e1cib/data/"), ".")
		if len(parts) == 4 && strings.EqualFold(parts[2], "Таблица") && strings.Contains(params, "=") {
			return nil
		}
		return errors.New("invalid external data source link")
	}
	if !strings.HasPrefix(params, "ref=") || !guidHex.MatchString(strings.TrimPrefix(params, "ref=")) {
		return errors.New("invalid navigation reference")
	}
	return nil
}
func normalize(name string, a object) error {
	trim := func(key string) {
		if s, ok := a[key].(string); ok {
			a[key] = strings.TrimSpace(s)
			if a[key] == "" {
				delete(a, key)
			}
		}
	}
	switch name {
	case "get_metadata":
		for _, k := range []string{"filter", "attribute_mask", "meta_type", "name_mask"} {
			trim(k)
		}
		if s, ok := a["extension_name"].(string); ok && s != "" {
			if strings.TrimSpace(s) == "" {
				return errors.New("empty extension name")
			}
			a["extension_name"] = strings.TrimSpace(s)
		}
		if sections, ok := a["sections"].([]any); ok {
			var cleaned []string
			allowed := []string{"properties", "forms", "commands", "layouts", "predefined", "movements", "characteristics"}
			for _, val := range sections {
				s := strings.ToLower(strings.TrimSpace(val.(string)))
				if s == "" {
					continue
				}
				if !slices.Contains(allowed, s) {
					return fmt.Errorf("invalid section %q", s)
				}
				if !slices.Contains(cleaned, s) {
					cleaned = append(cleaned, s)
				}
			}
			delete(a, "sections")
			if len(cleaned) > 0 {
				if a["filter"] == nil || a["attribute_mask"] != nil {
					return errors.New("sections require a detail filter")
				}
				a["sections"] = cleaned
			}
		}
		if a["types_limit"] != nil || a["types_offset"] != nil {
			if a["filter"] == nil || a["meta_type"] != nil || a["name_mask"] != nil || a["attribute_mask"] != nil || a["extension_name"] == "" {
				return errors.New("incompatible types pagination filters")
			}
		}
	case "get_object_by_link":
		trim("link")
		s, _ := a["link"].(string)
		return navigation(s, true)
	case "get_link_of_object":
		return reference(a["object_description"])
	case "find_references_to_object":
		if scope, ok := a["search_scope"].([]any); ok {
			for _, v := range scope {
				if !slices.Contains([]string{"documents", "catalogs", "information_registers", "accumulation_registers", "accounting_registers", "calculation_registers"}, v.(string)) {
					return errors.New("invalid search scope")
				}
			}
		}
		return reference(a["target_object_description"])
	case "get_event_log":
		for _, key := range []string{"start_date", "end_date"} {
			trim(key)
			if v, ok := a[key].(string); ok && !logDate.MatchString(v) {
				return errors.New("invalid ISO 8601 date")
			}
		}
		if n, _ := integer(a["same_second_offset"]); n > 0 && a["start_date"] == nil {
			return errors.New("same_second_offset requires start_date")
		}
		if levels, ok := a["levels"].([]any); ok {
			for i, v := range levels {
				s := strings.TrimSpace(v.(string))
				if !slices.Contains([]string{"Information", "Warning", "Error", "Note"}, s) {
					return errors.New("invalid event log level")
				}
				levels[i] = s
			}
		}
		if v := a["object_description"]; v != nil {
			return reference(v)
		}
		if link, ok := a["link"].(string); ok && link != "" {
			return navigation(strings.TrimSpace(link), false)
		}
	case "get_screenshot":
		if link, ok := a["link"].(string); ok {
			if strings.Contains(strings.ToLower(link), "e1cib/data/внешнийисточникданных.") {
				return errors.New("unsupported screenshot link")
			}
			return navigation(strings.TrimSpace(link), false)
		}
	}
	return nil
}
