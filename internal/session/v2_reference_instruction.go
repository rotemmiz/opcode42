package session

import (
	"encoding/json"
	"strings"
)

const v2ReferenceSource = "core/reference-guidance"

// V2ReferenceInstruction is the described portion of a location's reference catalog.
// Observations use catalog name order. An empty slice removes the source.
type V2ReferenceInstruction struct {
	Name        string `json:"name"`
	Path        string `json:"path"`
	Description string `json:"description"`
}

func observeV2References(observed map[string]v2InstructionValue, current []V2ReferenceInstruction) (hash, notice string, err error) {
	previous, exists := observed[v2ReferenceSource]
	if len(current) == 0 {
		if !exists {
			return "", "", nil
		}
		delete(observed, v2ReferenceSource)
		return "removed", "Project reference guidance is no longer available. Do not use previously listed references.", nil
	}
	value, _ := json.Marshal(current)
	hash, err = v2InstructionHash(value)
	if err != nil || hash == previous.Hash {
		return hash, "", err
	}
	block := renderV2References(current)
	observed[v2ReferenceSource] = v2InstructionValue{Hash: hash, Block: block, References: current}
	if !exists {
		return hash, block, nil
	}
	return hash, changeV2References(previous.References, current, block), nil
}

func renderV2References(references []V2ReferenceInstruction) string {
	lines := []string{
		"Project references provide additional directories that can be accessed when relevant.",
		"<available_references>",
	}
	for _, reference := range references {
		lines = appendV2Reference(lines, reference)
	}
	return strings.Join(append(lines, "</available_references>"), "\n")
}

func appendV2Reference(lines []string, reference V2ReferenceInstruction) []string {
	return append(lines,
		"  <reference>",
		"    <name>"+reference.Name+"</name>",
		"    <path>"+reference.Path+"</path>",
		"    <description>"+reference.Description+"</description>",
		"  </reference>",
	)
}

func changeV2References(previous, current []V2ReferenceInstruction, block string) string {
	const replaced = "The available project references have changed. This list supersedes the previous reference list.\n"
	if len(previous) == 0 {
		// Older daemons can preserve the hash and block while dropping the typed rows.
		return replaced + block
	}
	prior := make(map[string]V2ReferenceInstruction, len(previous))
	for _, reference := range previous {
		prior[reference.Name] = reference
	}
	var added, changed, removed []string
	for _, reference := range current {
		before, exists := prior[reference.Name]
		switch {
		case !exists:
			added = appendV2Reference(added, reference)
		case before != reference:
			changed = appendV2Reference(changed, reference)
		}
		delete(prior, reference.Name)
	}
	for _, reference := range previous {
		if _, exists := prior[reference.Name]; exists {
			removed = append(removed, reference.Name)
		}
	}
	var lines []string
	if len(added) > 0 {
		lines = append(lines, "New project references are available in addition to those previously listed:")
		lines = append(lines, added...)
	}
	if len(changed) > 0 {
		lines = append(lines, "The following project references have changed. Each entry replaces the previously listed reference with the same name:")
		lines = append(lines, changed...)
	}
	if len(removed) > 0 {
		lines = append(lines, "The following project references are no longer available and must not be used: "+strings.Join(removed, ", ")+".")
	}
	if len(lines) == 0 {
		return replaced + block
	}
	return strings.Join(lines, "\n")
}
