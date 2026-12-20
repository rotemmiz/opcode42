package theme

import (
	"encoding/json"
	"strings"
)

// OpenCode V2 organizes colors into nested groups and references them by
// $path. Feed the supported semantic colors into the existing palette resolver.
func projectLocalTheme(base, mode map[string]any, dark bool) (Palette, bool) {
	defs := make(map[string]json.RawMessage)
	flattenThemeColors(defs, "", base)
	flattenThemeColors(defs, "", mode)
	tokens := make(map[string]json.RawMessage)
	for target, path := range localV2Tokens {
		if _, ok := defs[path]; ok {
			tokens[target], _ = json.Marshal(path)
		}
	}
	return paletteFromTheme(themeJSON{Defs: defs, Theme: tokens}, dark), len(tokens) != 0
}

func flattenThemeColors(defs map[string]json.RawMessage, prefix string, tree map[string]any) {
	for name, value := range tree {
		path := prefix + name
		switch value := value.(type) {
		case map[string]any:
			flattenThemeColors(defs, path+".", value)
		case string:
			ref := strings.TrimPrefix(value, "$")
			if prefix == "hue." && strings.HasPrefix(value, "$hue.") {
				for _, step := range []string{"100", "200", "300", "400", "500", "600", "700", "800", "900"} {
					defs[path+"."+step], _ = json.Marshal(ref + "." + step)
				}
			} else {
				defs[path], _ = json.Marshal(ref)
			}
		}
	}
}

var localV2Tokens = map[string]string{
	"background":              "background.base",
	"backgroundPanel":         "background.raised.base",
	"backgroundElement":       "background.raised.high",
	"text":                    "text.base",
	"textMuted":               "text.muted",
	"primary":                 "hue.interactive.400",
	"secondary":               "hue.interactive.400",
	"accent":                  "hue.accent.400",
	"error":                   "text.feedback.error.base",
	"warning":                 "text.feedback.warning.base",
	"success":                 "text.feedback.success.base",
	"info":                    "text.feedback.info.base",
	"border":                  "border.base",
	"diffAdded":               "diff.text.added",
	"diffRemoved":             "diff.text.removed",
	"diffContext":             "diff.text.context",
	"diffHunkHeader":          "diff.text.hunkHeader",
	"diffAddedBg":             "diff.background.added",
	"diffRemovedBg":           "diff.background.removed",
	"diffContextBg":           "diff.background.context",
	"diffHighlightAdded":      "diff.highlight.added",
	"diffHighlightRemoved":    "diff.highlight.removed",
	"diffLineNumber":          "diff.lineNumber.text",
	"diffAddedLineNumberBg":   "diff.lineNumber.background.added",
	"diffRemovedLineNumberBg": "diff.lineNumber.background.removed",
	"syntaxComment":           "syntax.comment",
	"syntaxKeyword":           "syntax.keyword",
	"syntaxFunction":          "syntax.function",
	"syntaxVariable":          "syntax.variable",
	"syntaxString":            "syntax.string",
	"syntaxNumber":            "syntax.number",
	"syntaxType":              "syntax.type",
	"syntaxOperator":          "syntax.operator",
	"syntaxPunctuation":       "syntax.punctuation",
	"markdownText":            "markdown.text",
	"markdownHeading":         "markdown.heading",
	"markdownLink":            "markdown.link",
	"markdownLinkText":        "markdown.linkText",
	"markdownCode":            "markdown.code",
	"markdownBlockQuote":      "markdown.blockQuote",
	"markdownEmph":            "markdown.emphasis",
	"markdownStrong":          "markdown.strong",
	"markdownHorizontalRule":  "markdown.horizontalRule",
	"markdownListItem":        "markdown.listItem",
	"markdownListEnumeration": "markdown.listEnumeration",
	"markdownImage":           "markdown.image",
	"markdownImageText":       "markdown.imageText",
	"markdownCodeBlock":       "markdown.codeBlock",
}
