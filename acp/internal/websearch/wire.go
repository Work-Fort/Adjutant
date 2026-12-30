// SPDX-License-Identifier: Apache-2.0

package websearch

import (
	"io"

	adjutantv1 "github.com/Work-Fort/Proto/gen/go/workfort/adjutant/v1"
	"github.com/Work-Fort/Proto/wire"
	"google.golang.org/protobuf/proto"
)

// writeResponse prints the output of one search as a
// workfort.adjutant.v1.WebSearchResponse: results, or the failure e.
func writeResponse(w io.Writer, query, provider string, results []Result, e *Error) {
	writeJSON(w, response(query, provider, results, e))
}

// writeProviders prints all providers, and whether each is set up, as a
// workfort.adjutant.v1.WebSearchProviders.
func writeProviders(w io.Writer, env Env) {
	out := &adjutantv1.WebSearchProviders{}
	for i, p := range Providers {
		e := p.Ready(env)
		out.Providers = append(out.Providers, &adjutantv1.WebSearchProvider{
			Name: p.Name(), Default: proto.Bool(i == 0), Ready: proto.Bool(e == nil), Error: e.proto()})
	}
	writeJSON(w, out)
}

// response is the output of one search: results, or the failure e.
func response(query, provider string, results []Result, e *Error) *adjutantv1.WebSearchResponse {
	r := &adjutantv1.WebSearchResponse{Query: proto.String(query), Provider: proto.String(provider), Error: e.proto()}
	for _, res := range results {
		r.Results = append(r.Results, &adjutantv1.WebSearchResult{
			Rank: res.Rank, Title: proto.String(res.Title), Url: res.URL, Snippet: res.Snippet, Provider: res.Provider})
	}
	return r
}

func (e *Error) proto() *adjutantv1.WebSearchError {
	if e == nil {
		return nil
	}
	return &adjutantv1.WebSearchError{Code: e.Code, Message: e.Message}
}

// writeJSON prints m as one line of snake_case ProtoJSON (Proto's wire
// helpers). Empty lists, such as no results, are left out.
func writeJSON(w io.Writer, m proto.Message) {
	b, err := wire.Marshal(m)
	if err != nil {
		b = []byte(`{"error":{"code":"` + CodeBadResponse + `","message":"could not encode the output"}}`)
	}
	_, _ = w.Write(append(b, '\n'))
}
