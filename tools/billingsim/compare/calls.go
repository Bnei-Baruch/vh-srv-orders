package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sort"
)

type callEntry struct {
	Kind     string `json:"kind"`
	Route    string `json:"route"`
	Terminal string `json:"terminal"`
	Case     string `json:"case"`
	Answer   string `json:"answer"`
	Bearer   bool   `json:"bearer"`
	Path     string `json:"path"`
}

// callSummary counts a run's calls to the fake by what was asked and answered.
type callSummary struct {
	counts    map[string]int
	noBearer  int
	unhandled map[string]int
}

func summarizeCalls(path string) (callSummary, error) {
	file, err := os.Open(path)
	if err != nil {
		return callSummary{}, fmt.Errorf("summarizeCalls: %w", err)
	}
	defer file.Close()
	return readCalls(file)
}

func readCalls(r io.Reader) (callSummary, error) {
	summary := callSummary{counts: map[string]int{}, unhandled: map[string]int{}}
	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		var entry callEntry
		if err := json.Unmarshal(scanner.Bytes(), &entry); err != nil {
			return summary, fmt.Errorf("readCalls: %w", err)
		}
		switch entry.Kind {
		case "charge":
			summary.counts[fmt.Sprintf("charge %s  case %s -> %s", entry.Route, entry.Case, entry.Answer)]++
			if !entry.Bearer {
				summary.noBearer++
			}
		case "status":
			summary.counts[fmt.Sprintf("status  case %s -> %s", entry.Case, entry.Answer)]++
		case "unhandled":
			summary.unhandled[entry.Path]++
		}
	}
	if err := scanner.Err(); err != nil {
		return summary, fmt.Errorf("readCalls: %w", err)
	}
	return summary, nil
}

func (s callSummary) print(w io.Writer) {
	printCounts(w, s.counts)
	if s.noBearer > 0 {
		fmt.Fprintf(w, "  %6d  charges sent without a bearer token\n", s.noBearer)
	}
	if len(s.unhandled) > 0 {
		fmt.Fprintln(w, "  unhandled paths (the fake answered 404; extend it):")
		printCounts(w, s.unhandled)
	}
}

func printCounts(w io.Writer, counts map[string]int) {
	keys := make([]string, 0, len(counts))
	for key := range counts {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		fmt.Fprintf(w, "  %6d  %s\n", counts[key], key)
	}
}
