package configloader

import (
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
)

// EnhanceConfigError adds source context and hints to YAML parse errors.
func EnhanceConfigError(configFile string, format string, originalErr error) error {
	if format != "yaml" {
		return fmt.Errorf("failed to load config file: %w", originalErr)
	}

	info, ok := parseYAMLError(originalErr)
	if !ok {
		return fmt.Errorf("failed to load config file: %w", originalErr)
	}

	content, err := os.ReadFile(configFile)
	if err != nil {
		return fmt.Errorf("failed to load config file: %w", originalErr)
	}

	lines := strings.Split(string(content), "\n")

	hint, hintLine := detectCommonMistakes(lines, info.Line)

	contextLine := info.Line
	if hint != "" && hintLine > 0 {
		contextLine = hintLine
	}

	enhanced := formatErrorWithContext(configFile, lines, contextLine, info, hint)
	return errors.New(enhanced)
}

type yamlErrorInfo struct {
	Line    int
	Column  int
	Message string
}

func parseYAMLError(err error) (*yamlErrorInfo, bool) {
	if err == nil {
		return nil, false
	}

	errStr := err.Error()

	lineColPattern := regexp.MustCompile(`yaml: line (\d+): column (\d+): (.+)`)
	lineOnlyPattern := regexp.MustCompile(`yaml: line (\d+): (.+)`)

	if matches := lineColPattern.FindStringSubmatch(errStr); matches != nil {
		var line, col int
		fmt.Sscanf(matches[1], "%d", &line)
		fmt.Sscanf(matches[2], "%d", &col)
		return &yamlErrorInfo{
			Line:    line,
			Column:  col,
			Message: matches[3],
		}, true
	}

	if matches := lineOnlyPattern.FindStringSubmatch(errStr); matches != nil {
		var line int
		fmt.Sscanf(matches[1], "%d", &line)
		return &yamlErrorInfo{
			Line:    line,
			Column:  0,
			Message: matches[2],
		}, true
	}

	return nil, false
}

func formatErrorWithContext(configFile string, lines []string, contextLine int, info *yamlErrorInfo, hint string) string {
	var b strings.Builder

	b.WriteString(fmt.Sprintf("YAML syntax error in %s\n\n", configFile))

	startLine := max(1, contextLine-1)
	endLine := min(len(lines), contextLine+1)

	lineNumWidth := len(fmt.Sprintf("%d", endLine))

	for i := startLine; i <= endLine; i++ {
		if i-1 < len(lines) {
			lineContent := lines[i-1]
			displayContent := strings.ReplaceAll(lineContent, "\t", "→   ")
			b.WriteString(fmt.Sprintf("  %*d | %s\n", lineNumWidth, i, displayContent))

			if i == info.Line && info.Column > 0 {
				padding := strings.Repeat(" ", lineNumWidth+4+info.Column-1)
				b.WriteString(fmt.Sprintf("%s^ %s\n", padding, info.Message))
			}
		}
	}

	if hint != "" {
		b.WriteString(fmt.Sprintf("\n   Hint: %s\n", hint))
	} else if info.Message != "" && info.Column == 0 {
		b.WriteString(fmt.Sprintf("\n   Error: %s\n", info.Message))
	}

	return b.String()
}

// detectCommonMistakes returns the first matching hint and its line number.
func detectCommonMistakes(lines []string, errorLine int) (hint string, hintLine int) {
	if line, ok := detectTabIndentation(lines); ok {
		return "YAML requires spaces for indentation, not tabs. Replace the tab with spaces.", line
	}

	if suggestion, line, ok := detectMissingColon(lines, errorLine); ok {
		return suggestion, line
	}

	if suggestion, line, ok := detectInconsistentIndent(lines, errorLine); ok {
		return suggestion, line
	}

	if suggestion, line, ok := detectUnquotedSpecialChars(lines, errorLine); ok {
		return suggestion, line
	}

	if suggestion, line, ok := detectBadListIndent(lines, errorLine); ok {
		return suggestion, line
	}

	return "", 0
}

func detectMissingColon(lines []string, errorLine int) (suggestion string, line int, ok bool) {
	// YAML parsers can report a missing colon on the following line.
	checkLines := []int{errorLine, errorLine - 1}

	for _, checkLine := range checkLines {
		if checkLine < 1 || checkLine > len(lines) {
			continue
		}

		lineContent := lines[checkLine-1]
		trimmed := strings.TrimSpace(lineContent)

		if trimmed == "" || strings.HasPrefix(trimmed, "#") || strings.Contains(trimmed, ":") {
			continue
		}

		if strings.HasPrefix(trimmed, "-") {
			continue
		}

		parts := strings.SplitN(trimmed, " ", 2)
		if len(parts) == 2 && isValidYAMLKey(parts[0]) && parts[1] != "" {
			suggestion := fmt.Sprintf("Line %d appears to be missing a ':' after '%s'. Did you mean '%s: %s'?",
				checkLine, parts[0], parts[0], parts[1])
			return suggestion, checkLine, true
		}
	}

	return "", 0, false
}

func detectTabIndentation(lines []string) (line int, ok bool) {
	for i, lineContent := range lines {
		if strings.HasPrefix(lineContent, "\t") {
			return i + 1, true
		}
		for j, ch := range lineContent {
			if ch == '\t' {
				return i + 1, true
			}
			if ch != ' ' {
				break
			}
			_ = j
		}
	}
	return 0, false
}

func detectInconsistentIndent(lines []string, errorLine int) (suggestion string, line int, ok bool) {
	if len(lines) < 2 {
		return "", 0, false
	}

	indentUnit := detectIndentUnit(lines)
	if indentUnit == 0 {
		return "", 0, false
	}

	startCheck := max(0, errorLine-3)
	endCheck := min(len(lines), errorLine+1)

	for i := startCheck; i < endCheck; i++ {
		lineContent := lines[i]
		if strings.TrimSpace(lineContent) == "" || strings.HasPrefix(strings.TrimSpace(lineContent), "#") {
			continue
		}

		indent := countLeadingSpaces(lineContent)
		if indent > 0 && indent%indentUnit != 0 {
			return fmt.Sprintf("Inconsistent indentation on line %d. Expected indentation to be a multiple of %d spaces.", i+1, indentUnit), i + 1, true
		}
	}

	return "", 0, false
}

func detectUnquotedSpecialChars(lines []string, errorLine int) (suggestion string, line int, ok bool) {
	checkLines := []int{errorLine - 1, errorLine}

	specialChars := []string{":", "@", "#", "{", "}", "[", "]", "*", "&", "!", "|", ">", "'", "\"", "%"}

	for _, lineNum := range checkLines {
		if lineNum < 1 || lineNum > len(lines) {
			continue
		}

		lineContent := lines[lineNum-1]
		trimmed := strings.TrimSpace(lineContent)

		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}

		if colonIdx := strings.Index(trimmed, ":"); colonIdx > 0 && colonIdx < len(trimmed)-1 {
			value := strings.TrimSpace(trimmed[colonIdx+1:])

			if (strings.HasPrefix(value, "\"") && strings.HasSuffix(value, "\"")) ||
				(strings.HasPrefix(value, "'") && strings.HasSuffix(value, "'")) {
				continue
			}

			if value == "" {
				continue
			}

			for _, special := range specialChars {
				if strings.Contains(value, special) {
					return fmt.Sprintf("Value on line %d contains special character '%s'. Try quoting the value: '%s'",
						lineNum, special, value), lineNum, true
				}
			}
		}
	}

	return "", 0, false
}

func detectBadListIndent(lines []string, errorLine int) (suggestion string, line int, ok bool) {
	if errorLine < 1 || errorLine > len(lines) {
		return "", 0, false
	}

	lineContent := lines[errorLine-1]
	trimmed := strings.TrimSpace(lineContent)

	if !strings.HasPrefix(trimmed, "- ") && trimmed != "-" {
		return "", 0, false
	}

	currentIndent := countLeadingSpaces(lineContent)

	for i := errorLine - 2; i >= 0; i-- {
		prevLine := lines[i]
		prevTrimmed := strings.TrimSpace(prevLine)

		if prevTrimmed == "" || strings.HasPrefix(prevTrimmed, "#") {
			continue
		}

		prevIndent := countLeadingSpaces(prevLine)

		if prevIndent < currentIndent && strings.HasSuffix(prevTrimmed, ":") {
			expectedIndent := prevIndent + detectIndentUnit(lines)
			if expectedIndent == 0 {
				expectedIndent = prevIndent + 2
			}

			if currentIndent != expectedIndent {
				return fmt.Sprintf("List item on line %d has incorrect indentation. Expected %d spaces, found %d.",
					errorLine, expectedIndent, currentIndent), errorLine, true
			}
			break
		}

		if prevIndent <= currentIndent && !strings.HasPrefix(prevTrimmed, "-") {
			break
		}
	}

	return "", 0, false
}

func isValidYAMLKey(s string) bool {
	if s == "" {
		return false
	}
	matched, _ := regexp.MatchString(`^[a-zA-Z_][a-zA-Z0-9_-]*$`, s)
	return matched
}

func countLeadingSpaces(s string) int {
	count := 0
	for _, ch := range s {
		if ch == ' ' {
			count++
		} else {
			break
		}
	}
	return count
}

func detectIndentUnit(lines []string) int {
	indents := make(map[int]int)

	for _, line := range lines {
		if strings.TrimSpace(line) == "" {
			continue
		}
		indent := countLeadingSpaces(line)
		if indent > 0 {
			indents[indent]++
		}
	}

	minIndent := 0
	for indent := range indents {
		if indent > 0 && (minIndent == 0 || indent < minIndent) {
			minIndent = indent
		}
	}

	if minIndent == 2 || minIndent == 4 {
		return minIndent
	}

	if minIndent > 0 {
		return minIndent
	}

	return 2
}
