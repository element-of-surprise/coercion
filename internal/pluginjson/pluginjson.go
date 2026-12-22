// Package pluginjson contains compatibility options for plugin-defined JSON types.
package pluginjson

import "github.com/go-json-experiment/json"

// LegacyFormatTags enables the experimental format tag for plugin request and response types.
func LegacyFormatTags() json.Options {
	return json.ExperimentalSupportFormatTag(true)
}
