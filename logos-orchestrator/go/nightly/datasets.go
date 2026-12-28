package nightly

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"logos.local/orchestrator/internal/pythonjson"
)

const datasetAPI = "https://huggingface.co/api/datasets"
const viewerAPI = "https://datasets-server.huggingface.co"

var datasetID = regexp.MustCompile(`^[\pL\pN_.-]+/[\pL\pN_.-]+$`)

type datasetFailure struct {
	status  int
	message string
}

func (a *API) getDataset(r *http.Request, endpoint string, query url.Values, dest any) (http.Header, *datasetFailure) {
	c := a.DatasetClient
	if c == nil {
		c = &http.Client{Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	q, _ := http.NewRequestWithContext(r.Context(), http.MethodGet, endpoint+"?"+query.Encode(), nil)
	res, err := c.Do(q)
	if err != nil {
		return nil, &datasetFailure{503, "Could not load Hugging Face metadata. Try again."}
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		switch res.StatusCode {
		case 400, 401, 403, 404, 422:
			return nil, &datasetFailure{400, "Dataset metadata unavailable. Choose a public, ungated dataset supported by the Hugging Face viewer."}
		}
		return nil, &datasetFailure{503, "Hugging Face is temporarily unavailable. Try again."}
	}
	d := json.NewDecoder(res.Body)
	d.UseNumber()
	if d.Decode(dest) != nil || d.Decode(new(any)) != io.EOF {
		return nil, &datasetFailure{503, "Could not load Hugging Face metadata. Try again."}
	}
	return res.Header, nil
}
func truthy(raw json.RawMessage) bool {
	switch string(raw) {
	case "", "null", "false", `""`, "0", "[]", "{}":
		return false
	}
	return true
}
func nextCursor(headers http.Header) any {
	for _, line := range headers.Values("Link") {
		for _, link := range strings.Split(line, ",") {
			href, attr, ok := strings.Cut(strings.TrimSpace(link), ">")
			if !ok {
				continue
			}
			next := false
			for x := range strings.SplitSeq(attr, ";") {
				k, v, ok := strings.Cut(strings.TrimSpace(x), "=")
				if ok && k == "rel" && slices.Contains(strings.Fields(strings.Trim(v, `"`)), "next") {
					next = true
				}
			}
			if !next {
				continue
			}
			u, e := url.Parse(strings.TrimPrefix(href, "<"))
			if e == nil && u.Query().Get("cursor") != "" {
				return u.Query().Get("cursor")
			}
		}
	}
	return nil
}
func (a *API) searchDatasets(w http.ResponseWriter, r *http.Request) {
	var p struct {
		Query  string  `json:"query"`
		Cursor *string `json:"cursor"`
	}
	if !receive(w, r, &p) {
		return
	}
	if utf8.RuneCountInString(p.Query) > 200 || p.Cursor != nil && utf8.RuneCountInString(*p.Cursor) > 4096 {
		fail(w, 422, "Search fields exceed their maximum length")
		return
	}
	query := url.Values{"search": {p.Query}, "limit": {"20"}, "sort": {"downloads"}, "direction": {"-1"}}
	if p.Cursor != nil && *p.Cursor != "" {
		query.Set("cursor", *p.Cursor)
	}
	var rows []struct {
		ID             string
		Private, Gated json.RawMessage
	}
	h, f := a.getDataset(r, datasetAPI, query, &rows)
	if f != nil {
		fail(w, f.status, f.message)
		return
	}
	output := []data{}
	for _, row := range rows {
		if row.ID != "" && !truthy(row.Private) && !truthy(row.Gated) {
			output = append(output, data{"id": row.ID})
		}
	}
	reply(w, 200, data{"datasets": output, "next_cursor": nextCursor(h)})
}

type datasetRow struct {
	Index     *int                       `json:"row_idx"`
	Truncated []string                   `json:"truncated_cells"`
	Cells     map[string]json.RawMessage `json:"row"`
}

func previewValue(raw json.RawMessage) (*string, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	if raw[0] == '"' {
		var s string
		if e := json.Unmarshal(raw, &s); e != nil {
			return nil, e
		}
		return &s, nil
	}
	s, e := pythonjson.Format(raw, false)
	return &s, e
}

type datasetSelection struct {
	Dataset string `json:"dataset"`
	Subset  string `json:"subset"`
	Split   string `json:"split"`
}

func (a *API) datasetMetadata(w http.ResponseWriter, r *http.Request) {
	var p datasetSelection
	if !receive(w, r, &p) {
		return
	}
	info, f := a.datasetInfo(r, p)
	if f != nil {
		fail(w, f.status, f.message)
		return
	}
	reply(w, 200, info)
}

func (a *API) datasetInfo(r *http.Request, p datasetSelection) (data, *datasetFailure) {
	if !datasetID.MatchString(p.Dataset) || utf8.RuneCountInString(p.Dataset) > 200 || utf8.RuneCountInString(p.Subset) > 200 || utf8.RuneCountInString(p.Split) > 100 {
		return nil, &datasetFailure{422, "Invalid dataset or split"}
	}
	var listing struct {
		Splits []struct{ Config, Split string }
	}
	_, f := a.getDataset(r, viewerAPI+"/splits", url.Values{"dataset": {p.Dataset}}, &listing)
	if f != nil {
		return nil, f
	}
	if len(listing.Splits) == 0 {
		return nil, &datasetFailure{400, "No dataset splits are available yet. Try another dataset."}
	}
	splits := []data{}
	for _, s := range listing.Splits {
		splits = append(splits, data{"subset": s.Config, "split": s.Split})
	}
	if p.Subset == "" {
		p.Subset = listing.Splits[0].Config
		for _, s := range listing.Splits {
			if s.Config == "main" {
				p.Subset = "main"
				break
			}
		}
	}
	var available []string
	for _, s := range listing.Splits {
		if s.Config == p.Subset {
			available = append(available, s.Split)
		}
	}
	if p.Split == "" && len(available) > 0 {
		p.Split = available[0]
		if slices.Contains(available, "test") {
			p.Split = "test"
		}
	}
	if !slices.Contains(available, p.Split) {
		return nil, &datasetFailure{400, "The selected dataset configuration or split does not exist."}
	}
	var preview struct {
		Features []struct {
			Name string
			Type json.RawMessage
		}
		Rows []datasetRow
	}
	_, f = a.getDataset(r, viewerAPI+"/first-rows", url.Values{"dataset": {p.Dataset}, "config": {p.Subset}, "split": {p.Split}}, &preview)
	if f != nil {
		return nil, f
	}
	columns, selected := []string{}, []string{}
	refs := strings.Fields("answer answers response completion output target solution label")
	for _, feature := range preview.Features {
		var field struct{ DType string }
		_ = json.Unmarshal(feature.Type, &field)
		if field.DType == "string" || field.DType == "large_string" {
			columns = append(columns, feature.Name)
			selected = append(selected, feature.Name)
		} else if slices.Contains(refs, strings.ToLower(feature.Name)) {
			selected = append(selected, feature.Name)
		}
	}
	if len(columns) == 0 {
		return nil, &datasetFailure{400, "This dataset has no text columns. Select a dataset with a plain-text prompt column."}
	}
	formatted := []data{}
	for i, row := range preview.Rows[:min(5, len(preview.Rows))] {
		cells := data{}
		truncated := []string{}
		for _, key := range selected {
			val, err := previewValue(row.Cells[key])
			if err != nil {
				return nil, &datasetFailure{503, "Could not load Hugging Face metadata. Try again."}
			}
			cut := slices.Contains(row.Truncated, key)
			if val != nil && utf8.RuneCountInString(*val) > 2000 {
				s := string([]rune(*val)[:2000])
				val = &s
				cut = true
			}
			if cut {
				truncated = append(truncated, key)
			}
			cells[key] = val
		}
		index := i
		if row.Index != nil {
			index = *row.Index
		}
		formatted = append(formatted, data{"row_index": index, "cells": cells, "truncated_columns": truncated})
	}
	return data{"dataset": p.Dataset, "subset": p.Subset, "split": p.Split, "splits": splits, "text_columns": columns, "preview_columns": selected, "preview_rows": formatted}, nil
}
