package config

import (
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	"github.com/knadh/koanf/parsers/json"
	"github.com/knadh/koanf/parsers/toml"
	"github.com/knadh/koanf/parsers/yaml"
	"github.com/knadh/koanf/v2"
)

func GetConfigFormat(configFile string) (string, error) {
	ext := filepath.Ext(configFile)
	switch ext {
	case ".json":
		return "json", nil
	case ".yaml", ".yml":
		return "yaml", nil
	case ".toml":
		return "toml", nil
	default:
		return "", fmt.Errorf("unsupported config file type: %s", ext)
	}
}

func GetConfigParser(format string) (koanf.Parser, error) {
	var parser koanf.Parser
	switch format {
	case "json":
		parser = json.Parser()
	case "yaml":
		parser = yaml.Parser()
	case "toml":
		parser = toml.Parser()
	default:
		return nil, fmt.Errorf("unsupported config file type: %s", format)
	}
	return parser, nil
}

// GetFieldNameForFormat returns the field name for the given format.
func GetFieldNameForFormat(v any, fieldName, format string) string {
	t := reflect.TypeOf(v)
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}

	field, found := t.FieldByName(fieldName)
	if !found {
		return fieldName
	}

	var tag string
	switch strings.ToLower(format) {
	case "json":
		tag = field.Tag.Get("json")
	case "yaml", "yml":
		tag = field.Tag.Get("yaml")
	case "toml":
		tag = field.Tag.Get("toml")
	default:
		return fieldName
	}

	if tag == "" || tag == "-" {
		return fieldName
	}

	parts := strings.Split(tag, ",")
	return parts[0]
}

func CheckUnknownFields(structType reflect.Type, configKeys []string, format string) error {
	knownFields := getKnownFields(structType, format)

	unknownFields := make([]string, 0)
	for _, key := range configKeys {
		if !isValidConfigKey(key, knownFields) {
			unknownFields = append(unknownFields, key)
		}
	}

	if len(unknownFields) > 0 {
		return fmt.Errorf("unknown config fields found: %v", unknownFields)
	}

	return nil
}

// isValidConfigKey accepts dynamic map keys between known fields.
func isValidConfigKey(key string, knownFields []string) bool {
	if slices.Contains(knownFields, key) {
		return true
	}

	parts := strings.Split(key, ".")

	if len(parts) >= 3 && parts[0] == "targets" {
		targetFieldKey := "targets." + strings.Join(parts[2:], ".")
		return slices.Contains(knownFields, targetFieldKey)
	}

	if len(parts) >= 2 && parts[0] == "images" {
		if len(parts) == 2 {
			return true
		}
		imageFieldKey := "images." + strings.Join(parts[2:], ".")
		return slices.Contains(knownFields, imageFieldKey)
	}

	if len(parts) >= 4 && parts[0] == "secret_providers" {
		providerFieldKey := "secret_providers." + parts[1] + "." + strings.Join(parts[3:], ".")
		return slices.Contains(knownFields, providerFieldKey)
	}

	return false
}

func getKnownFields(structType reflect.Type, format string) []string {
	var fields []string
	collectFields(structType, format, "", &fields)
	return fields
}

func collectFields(structType reflect.Type, format string, prefix string, fields *[]string) {
	if structType.Kind() == reflect.Pointer {
		structType = structType.Elem()
	}
	if structType.Kind() != reflect.Struct {
		return
	}

	for field := range structType.Fields() {
		if !field.IsExported() {
			continue
		}

		fieldType := field.Type
		if fieldType.Kind() == reflect.Pointer {
			fieldType = fieldType.Elem()
		}

		if field.Anonymous && fieldType.Kind() == reflect.Struct {
			// Embedded fields share their parent's prefix.
			collectFields(fieldType, format, prefix, fields)
			continue
		}

		fieldName := getFieldTagName(field, format)
		if fieldName == "" || fieldName == "-" {
			continue
		}

		fullFieldName := fieldName
		if prefix != "" {
			fullFieldName = prefix + "." + fieldName
		}
		*fields = append(*fields, fullFieldName)

		if fieldType.Kind() == reflect.Map {
			valueType := fieldType.Elem()
			if valueType.Kind() == reflect.Pointer {
				valueType = valueType.Elem()
			}
			if valueType.Kind() == reflect.Struct {
				// Map keys vary, so the schema includes only the value fields.
				collectFields(valueType, format, fullFieldName, fields)
			} else if valueType.Kind() == reflect.Map {
				nestedValueType := valueType.Elem()
				if nestedValueType.Kind() == reflect.Pointer {
					nestedValueType = nestedValueType.Elem()
				}
				if nestedValueType.Kind() == reflect.Struct {
					collectFields(nestedValueType, format, fullFieldName, fields)
				}
			}
		} else if fieldType.Kind() == reflect.Struct {
			collectFields(fieldType, format, fullFieldName, fields)
		} else if fieldType.Kind() == reflect.Slice {
			elemType := fieldType.Elem()
			if elemType.Kind() == reflect.Pointer {
				elemType = elemType.Elem()
			}
			if elemType.Kind() == reflect.Struct {
				collectFields(elemType, format, fullFieldName, fields)
			}
		}
	}
}

func getFieldTagName(field reflect.StructField, format string) string {
	var tag string
	switch strings.ToLower(format) {
	case "json":
		tag = field.Tag.Get("json")
	case "yaml", "yml":
		tag = field.Tag.Get("yaml")
	case "toml":
		tag = field.Tag.Get("toml")
	default:
		return strings.ToLower(field.Name)
	}

	if tag == "" {
		return strings.ToLower(field.Name)
	}

	parts := strings.Split(tag, ",")
	tagName := parts[0]

	if tagName == "-" {
		return ""
	}

	return tagName
}
