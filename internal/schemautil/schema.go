// Package schemautil loads the embedded Linear GraphQL schema lazily for
// offline `linear schema` queries and `issue list --filter` validation.
package schemautil

import (
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"

	graphqlassets "github.com/jihuanshe/linear/graphql"
	"github.com/jihuanshe/linear/internal/clierr"
	"github.com/vektah/gqlparser/v2"
	"github.com/vektah/gqlparser/v2/ast"
	"github.com/vektah/gqlparser/v2/formatter"
)

var (
	schemaOnce sync.Once
	schemaInst *ast.Schema
	schemaErr  error
)

// Load parses the embedded graphql/schema.graphql once per process.
func Load() (*ast.Schema, error) {
	schemaOnce.Do(func() {
		s, err := gqlparser.LoadSchema(&ast.Source{
			Name:  "graphql/schema.graphql",
			Input: graphqlassets.SchemaSDL,
		})
		if err != nil {
			schemaErr = fmt.Errorf("failed to parse embedded GraphQL schema: %w", err)
			return
		}
		schemaInst = s
	})
	return schemaInst, schemaErr
}

// RawSDL returns the verbatim embedded schema SDL text.
func RawSDL() string {
	return graphqlassets.SchemaSDL
}

// ValidateInputObject validates a decoded JSON map against a named GraphQL
// input object type (such as `IssueFilter`) offline before any network call.
func ValidateInputObject(typeName string, value map[string]any) error {
	schema, err := Load()
	if err != nil {
		return clierr.Wrap(clierr.InternalError, err.Error(), "", err)
	}
	def := schema.Types[typeName]
	if def == nil || def.Kind != ast.InputObject {
		return clierr.New(clierr.InternalError, fmt.Sprintf("Schema input type %q not found.", typeName), "")
	}
	return validateValue(schema, &ast.Type{NamedType: typeName, NonNull: true}, value, "$")
}

func validateValue(schema *ast.Schema, typ *ast.Type, val any, path string) error {
	if val == nil {
		if typ.NonNull {
			return clierr.Validation(fmt.Sprintf("Invalid filter at %s: null is not allowed for non-null type %s.", path, typ.String()), "")
		}
		return nil
	}
	if typ.Elem != nil {
		arr, ok := val.([]any)
		if !ok {
			return clierr.Validation(fmt.Sprintf("Invalid filter at %s: expected array for %s.", path, typ.String()), "")
		}
		for i, item := range arr {
			if err := validateValue(schema, typ.Elem, item, fmt.Sprintf("%s[%d]", path, i)); err != nil {
				return err
			}
		}
		return nil
	}
	def := schema.Types[typ.NamedType]
	if def == nil {
		return nil
	}
	switch def.Kind {
	case ast.InputObject:
		obj, ok := val.(map[string]any)
		if !ok {
			return clierr.Validation(fmt.Sprintf("Invalid filter at %s: expected object for %s.", path, def.Name), "")
		}
		for k, v := range obj {
			f := def.Fields.ForName(k)
			if f == nil {
				return clierr.Validation(
					fmt.Sprintf("Unknown filter field %q on %s at %s.%s.", k, def.Name, path, k),
					fmt.Sprintf("Inspect valid fields with `linear schema %s`.", def.Name),
				)
			}
			if err := validateValue(schema, f.Type, v, path+"."+k); err != nil {
				return err
			}
		}
		for _, f := range def.Fields {
			if f.Type.NonNull && f.DefaultValue == nil {
				if _, exists := obj[f.Name]; !exists {
					return clierr.Validation(
						fmt.Sprintf("Missing required field %q on %s at %s.", f.Name, def.Name, path),
						fmt.Sprintf("Inspect valid fields with `linear schema %s`.", def.Name),
					)
				}
			}
		}
		return nil
	case ast.Enum:
		s, ok := val.(string)
		if !ok {
			return clierr.Validation(fmt.Sprintf("Invalid filter at %s: expected enum string for %s.", path, def.Name), "")
		}
		if def.EnumValues.ForName(s) == nil {
			allowed := make([]string, 0, len(def.EnumValues))
			for _, ev := range def.EnumValues {
				allowed = append(allowed, ev.Name)
			}
			return clierr.Validation(
				fmt.Sprintf("Invalid enum value %q for %s at %s.", s, def.Name, path),
				fmt.Sprintf("Allowed values: %s", strings.Join(allowed, ", ")),
			)
		}
		return nil
	case ast.Scalar:
		switch def.Name {
		case "String", "ID", "DateTime", "TimelessDate", "DateTimeOrDuration", "UUID", "JSON":
			if _, ok := val.(string); !ok {
				return clierr.Validation(fmt.Sprintf("Invalid filter at %s: expected string for %s.", path, def.Name), "")
			}
		case "Boolean":
			if _, ok := val.(bool); !ok {
				return clierr.Validation(fmt.Sprintf("Invalid filter at %s: expected boolean for Boolean.", path), "")
			}
		case "Int":
			switch n := val.(type) {
			case json.Number:
				if _, err := n.Int64(); err != nil {
					return clierr.Validation(fmt.Sprintf("Invalid filter at %s: expected integer for Int.", path), "")
				}
			case float64:
				if n != float64(int64(n)) {
					return clierr.Validation(fmt.Sprintf("Invalid filter at %s: expected integer for Int.", path), "")
				}
			default:
				return clierr.Validation(fmt.Sprintf("Invalid filter at %s: expected integer for Int.", path), "")
			}
		case "Float":
			switch n := val.(type) {
			case json.Number:
				if _, err := n.Float64(); err != nil {
					return clierr.Validation(fmt.Sprintf("Invalid filter at %s: expected number for Float.", path), "")
				}
			case float64:
			default:
				return clierr.Validation(fmt.Sprintf("Invalid filter at %s: expected number for Float.", path), "")
			}
		case "JSONObject":
			if _, ok := val.(map[string]any); !ok {
				return clierr.Validation(fmt.Sprintf("Invalid filter at %s: expected JSON object for JSONObject.", path), "")
			}
		}
	}
	return nil
}

// TypeInfo serializes a GraphQL type definition for `linear schema <Type>`.
func TypeInfo(name string) (map[string]any, string, error) {
	schema, err := Load()
	if err != nil {
		return nil, "", clierr.Wrap(clierr.InternalError, err.Error(), "", err)
	}
	def := schema.Types[name]
	if def == nil {
		return nil, "", clierr.NotFound(
			fmt.Sprintf("GraphQL type %q not found.", name),
			fmt.Sprintf("Search with `linear schema --search %s`.", name),
		)
	}
	var fields []map[string]any
	for _, f := range def.Fields {
		if strings.HasPrefix(f.Name, "__") {
			continue
		}
		fields = append(fields, formatFieldMap(f))
	}
	var enums []map[string]any
	for _, ev := range def.EnumValues {
		enums = append(enums, map[string]any{
			"name":        ev.Name,
			"description": ev.Description,
		})
	}
	var b strings.Builder
	formatter.NewFormatter(&b).FormatSchema(&ast.Schema{Types: map[string]*ast.Definition{def.Name: def}})
	doc := map[string]any{
		"name":        def.Name,
		"kind":        string(def.Kind),
		"description": def.Description,
	}
	if len(fields) > 0 {
		doc["fields"] = fields
	}
	if len(enums) > 0 {
		doc["enumValues"] = enums
	}
	if len(def.Types) > 0 {
		doc["possibleTypes"] = def.Types
	}
	if len(def.Interfaces) > 0 {
		doc["interfaces"] = def.Interfaces
	}
	return doc, formatTypeText(def), nil
}

// FieldInfo returns a single `Type.field` definition for `linear schema <Type.field>`.
func FieldInfo(spec string) (map[string]any, string, error) {
	parts := strings.Split(spec, ".")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return nil, "", clierr.Validation(
			fmt.Sprintf("Invalid field reference %q: expected `Type.field`.", spec),
			"Example: `linear schema Query.issues`.",
		)
	}
	schema, err := Load()
	if err != nil {
		return nil, "", clierr.Wrap(clierr.InternalError, err.Error(), "", err)
	}
	def := schema.Types[parts[0]]
	if def == nil {
		return nil, "", clierr.NotFound(fmt.Sprintf("GraphQL type %q not found.", parts[0]), "")
	}
	f := def.Fields.ForName(parts[1])
	if f == nil {
		return nil, "", clierr.NotFound(fmt.Sprintf("Field %q not found on type %q.", parts[1], parts[0]), "")
	}
	m := formatFieldMap(f)
	m["parentType"] = def.Name
	m["parentKind"] = string(def.Kind)
	var b strings.Builder
	fmt.Fprintf(&b, "%s.%s", def.Name, f.Name)
	if len(f.Arguments) > 0 {
		args := make([]string, 0, len(f.Arguments))
		for _, a := range f.Arguments {
			args = append(args, fmt.Sprintf("%s: %s", a.Name, a.Type.String()))
		}
		fmt.Fprintf(&b, "(%s)", strings.Join(args, ", "))
	}
	fmt.Fprintf(&b, ": %s\n", f.Type.String())
	if f.Description != "" {
		fmt.Fprintf(&b, "%s\n", f.Description)
	}
	return m, b.String(), nil
}

// Search performs case-insensitive substring matching on type and field names.
func Search(pattern string, limit int) ([]map[string]any, error) {
	if strings.TrimSpace(pattern) == "" {
		return nil, clierr.Validation("Search pattern must not be empty.", "")
	}
	schema, err := Load()
	if err != nil {
		return nil, clierr.Wrap(clierr.InternalError, err.Error(), "", err)
	}
	needle := strings.ToLower(pattern)
	typeNames := make([]string, 0, len(schema.Types))
	for name := range schema.Types {
		if !strings.HasPrefix(name, "__") {
			typeNames = append(typeNames, name)
		}
	}
	slices.Sort(typeNames)
	var matches []map[string]any
	for _, name := range typeNames {
		def := schema.Types[name]
		if strings.Contains(strings.ToLower(name), needle) {
			matches = append(matches, map[string]any{
				"match": "type",
				"name":  def.Name,
				"kind":  string(def.Kind),
			})
			if limit > 0 && len(matches) >= limit {
				return matches, nil
			}
		}
		for _, f := range def.Fields {
			if strings.HasPrefix(f.Name, "__") {
				continue
			}
			if strings.Contains(strings.ToLower(f.Name), needle) {
				matches = append(matches, map[string]any{
					"match":      "field",
					"parentType": def.Name,
					"name":       f.Name,
					"type":       f.Type.String(),
				})
				if limit > 0 && len(matches) >= limit {
					return matches, nil
				}
			}
		}
	}
	if matches == nil {
		matches = []map[string]any{}
	}
	return matches, nil
}

func formatFieldMap(f *ast.FieldDefinition) map[string]any {
	m := map[string]any{
		"name":        f.Name,
		"type":        f.Type.String(),
		"description": f.Description,
	}
	if len(f.Arguments) > 0 {
		args := make([]map[string]any, 0, len(f.Arguments))
		for _, a := range f.Arguments {
			args = append(args, map[string]any{
				"name":        a.Name,
				"type":        a.Type.String(),
				"description": a.Description,
			})
		}
		m["args"] = args
	}
	return m
}

func formatTypeText(def *ast.Definition) string {
	var b strings.Builder
	if def.Description != "" {
		fmt.Fprintf(&b, "\"\"\"%s\"\"\"\n", def.Description)
	}
	fmt.Fprintf(&b, "%s %s", strings.ToLower(string(def.Kind)), def.Name)
	switch def.Kind {
	case ast.Scalar:
		b.WriteByte('\n')
	case ast.Union:
		fmt.Fprintf(&b, " = %s\n", strings.Join(def.Types, " | "))
	case ast.Enum:
		b.WriteString(" {\n")
		for _, ev := range def.EnumValues {
			fmt.Fprintf(&b, "  %s\n", ev.Name)
		}
		b.WriteString("}\n")
	default:
		b.WriteString(" {\n")
		for _, f := range def.Fields {
			if strings.HasPrefix(f.Name, "__") {
				continue
			}
			fmt.Fprintf(&b, "  %s", f.Name)
			if len(f.Arguments) > 0 {
				args := make([]string, 0, len(f.Arguments))
				for _, a := range f.Arguments {
					args = append(args, fmt.Sprintf("%s: %s", a.Name, a.Type.String()))
				}
				fmt.Fprintf(&b, "(%s)", strings.Join(args, ", "))
			}
			fmt.Fprintf(&b, ": %s\n", f.Type.String())
		}
		b.WriteString("}\n")
	}
	return b.String()
}

// IntrospectionQuery fetches the full GraphQL schema for `schema --live`.
const IntrospectionQuery = `query IntrospectionQuery {
  __schema {
    queryType { name }
    mutationType { name }
    subscriptionType { name }
    types {
      kind
      name
      description
      fields(includeDeprecated: true) {
        name
        description
        args(includeDeprecated: true) {
          name
          description
          type { ...TypeRef }
          defaultValue
        }
        type { ...TypeRef }
        isDeprecated
        deprecationReason
      }
      inputFields(includeDeprecated: true) {
        name
        description
        type { ...TypeRef }
        defaultValue
      }
      interfaces { ...TypeRef }
      enumValues(includeDeprecated: true) {
        name
        description
        isDeprecated
        deprecationReason
      }
      possibleTypes { ...TypeRef }
    }
  }
}

fragment TypeRef on __Type {
  kind
  name
  ofType {
    kind
    name
    ofType {
      kind
      name
      ofType {
        kind
        name
        ofType {
          kind
          name
          ofType {
            kind
            name
            ofType {
              kind
              name
            }
          }
        }
      }
    }
  }
}`

type introTypeRef struct {
	Kind   string        `json:"kind"`
	Name   *string       `json:"name"`
	OfType *introTypeRef `json:"ofType"`
}

func (t *introTypeRef) sdl() string {
	if t == nil {
		return ""
	}
	switch t.Kind {
	case "NON_NULL":
		return t.OfType.sdl() + "!"
	case "LIST":
		return "[" + t.OfType.sdl() + "]"
	default:
		if t.Name != nil {
			return *t.Name
		}
		return ""
	}
}

// RenderIntrospectionSDL converts a GraphQL `__schema` JSON object into valid SDL.
func RenderIntrospectionSDL(rawSchema []byte) (string, error) {
	var payload struct {
		QueryType        *struct{ Name string } `json:"queryType"`
		MutationType     *struct{ Name string } `json:"mutationType"`
		SubscriptionType *struct{ Name string } `json:"subscriptionType"`
		Types            []struct {
			Kind        string  `json:"kind"`
			Name        string  `json:"name"`
			Description *string `json:"description"`
			Interfaces  []struct {
				Name string `json:"name"`
			} `json:"interfaces"`
			PossibleTypes []struct {
				Name string `json:"name"`
			} `json:"possibleTypes"`
			EnumValues []struct {
				Name              string  `json:"name"`
				Description       *string `json:"description"`
				IsDeprecated      bool    `json:"isDeprecated"`
				DeprecationReason *string `json:"deprecationReason"`
			} `json:"enumValues"`
			InputFields []struct {
				Name         string       `json:"name"`
				Description  *string      `json:"description"`
				Type         introTypeRef `json:"type"`
				DefaultValue *string      `json:"defaultValue"`
			} `json:"inputFields"`
			Fields []struct {
				Name              string       `json:"name"`
				Description       *string      `json:"description"`
				Type              introTypeRef `json:"type"`
				IsDeprecated      bool         `json:"isDeprecated"`
				DeprecationReason *string      `json:"deprecationReason"`
				Args              []struct {
					Name         string       `json:"name"`
					Description  *string      `json:"description"`
					Type         introTypeRef `json:"type"`
					DefaultValue *string      `json:"defaultValue"`
				} `json:"args"`
			} `json:"fields"`
		} `json:"types"`
	}
	if err := json.Unmarshal(rawSchema, &payload); err != nil {
		return "", err
	}
	builtins := map[string]bool{"String": true, "Int": true, "Float": true, "Boolean": true, "ID": true}
	sort.Slice(payload.Types, func(i, j int) bool { return payload.Types[i].Name < payload.Types[j].Name }) // anonymous element type: slices.SortFunc cannot name it
	var b strings.Builder
	writeDesc := func(indent string, d *string) {
		if d == nil || *d == "" {
			return
		}
		escaped := strings.ReplaceAll(*d, `"""`, `\"""`)
		if strings.Contains(escaped, "\n") {
			fmt.Fprintf(&b, "%s\"\"\"\n", indent)
			for line := range strings.SplitSeq(escaped, "\n") {
				fmt.Fprintf(&b, "%s%s\n", indent, line)
			}
			fmt.Fprintf(&b, "%s\"\"\"\n", indent)
		} else {
			fmt.Fprintf(&b, "%s\"\"\"%s\"\"\"\n", indent, escaped)
		}
	}
	for _, t := range payload.Types {
		if strings.HasPrefix(t.Name, "__") || builtins[t.Name] {
			continue
		}
		writeDesc("", t.Description)
		switch t.Kind {
		case "SCALAR":
			fmt.Fprintf(&b, "scalar %s\n\n", t.Name)
		case "UNION":
			names := make([]string, len(t.PossibleTypes))
			for i, pt := range t.PossibleTypes {
				names[i] = pt.Name
			}
			fmt.Fprintf(&b, "union %s = %s\n\n", t.Name, strings.Join(names, " | "))
		case "ENUM":
			fmt.Fprintf(&b, "enum %s {\n", t.Name)
			for _, ev := range t.EnumValues {
				writeDesc("  ", ev.Description)
				fmt.Fprintf(&b, "  %s", ev.Name)
				if ev.IsDeprecated {
					b.WriteString(" @deprecated")
					if ev.DeprecationReason != nil && *ev.DeprecationReason != "" {
						fmt.Fprintf(&b, "(reason: %q)", *ev.DeprecationReason)
					}
				}
				b.WriteByte('\n')
			}
			b.WriteString("}\n\n")
		case "INPUT_OBJECT":
			fmt.Fprintf(&b, "input %s {\n", t.Name)
			for _, f := range t.InputFields {
				writeDesc("  ", f.Description)
				fmt.Fprintf(&b, "  %s: %s", f.Name, f.Type.sdl())
				if f.DefaultValue != nil {
					fmt.Fprintf(&b, " = %s", *f.DefaultValue)
				}
				b.WriteByte('\n')
			}
			b.WriteString("}\n\n")
		case "OBJECT", "INTERFACE":
			kw := "type"
			if t.Kind == "INTERFACE" {
				kw = "interface"
			}
			fmt.Fprintf(&b, "%s %s", kw, t.Name)
			if len(t.Interfaces) > 0 {
				ifaces := make([]string, len(t.Interfaces))
				for i, iface := range t.Interfaces {
					ifaces[i] = iface.Name
				}
				fmt.Fprintf(&b, " implements %s", strings.Join(ifaces, " & "))
			}
			b.WriteString(" {\n")
			for _, f := range t.Fields {
				writeDesc("  ", f.Description)
				fmt.Fprintf(&b, "  %s", f.Name)
				if len(f.Args) > 0 {
					args := make([]string, len(f.Args))
					for i, a := range f.Args {
						s := fmt.Sprintf("%s: %s", a.Name, a.Type.sdl())
						if a.DefaultValue != nil {
							s += " = " + *a.DefaultValue
						}
						args[i] = s
					}
					fmt.Fprintf(&b, "(%s)", strings.Join(args, ", "))
				}
				fmt.Fprintf(&b, ": %s", f.Type.sdl())
				if f.IsDeprecated {
					b.WriteString(" @deprecated")
					if f.DeprecationReason != nil && *f.DeprecationReason != "" {
						fmt.Fprintf(&b, "(reason: %q)", *f.DeprecationReason)
					}
				}
				b.WriteByte('\n')
			}
			b.WriteString("}\n\n")
		}
	}
	return b.String(), nil
}
