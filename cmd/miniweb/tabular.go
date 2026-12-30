// Copyright 2017-2021 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
// Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
// rights in this software.

package main

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/sandia-minimega/minimega/v2/pkg/minicli"
	"github.com/sandia-minimega/minimega/v2/pkg/miniclient"
	log "github.com/sandia-minimega/minimega/v2/pkg/minilog"
)

// runTabularFunc provides a test seam for Android gateway resolver tests.
// Tests can override this to mock VM info responses.
var runTabularFunc = tabular

type tabularToMapper func(*minicli.Response, []string) map[string]string

func tabularToMap(resp *minicli.Response, row []string) map[string]string {
	res := map[string]string{
		"host": resp.Host,
	}

	for i, header := range resp.Header {
		if i < len(row) {
			res[header] = row[i]
		}
	}

	return res
}

func tabularToMapCols(columns []string) tabularToMapper {
	// create local copy of columns in case they get changed
	cols := make([]string, len(columns))
	copy(cols, columns)

	return func(resp *minicli.Response, row []string) map[string]string {
		res := map[string]string{}
		for _, column := range cols {
			if strings.Contains(column, "host") {
				res["host"] = resp.Host
				continue
			}

			for i, header := range resp.Header {
				if i < len(row) && strings.Contains(column, header) {
					res[header] = row[i]
				}
			}
		}
		return res
	}
}

// responseError joins the errors in the responses. It sorts them: hosts answer
// in any order, and a page compares the text with the previous one.
func responseError(all []*miniclient.Response) error {
	var errs []string
	for _, resps := range all {
		for _, resp := range resps.Resp {
			if resp.Error != "" {
				errs = append(errs, fmt.Sprintf("Error (%v): %v", resp.Host, resp.Error))
			}
		}
	}

	if len(errs) == 0 {
		return nil
	}

	slices.Sort(errs)
	return errors.New(strings.Join(errs, "\n"))
}

// tabular returns the rows of the command. It returns the errors in the
// responses only when no host has rows.
func tabular(cmd *Command) ([]map[string]string, error) {
	// copy all fields in header order
	mapper := tabularToMap

	if len(cmd.Columns) > 0 {
		// replace mapper to only copy fields in column order
		mapper = tabularToMapCols(cmd.Columns)
	}

	res := []map[string]string{}

	all, err := runAll(cmd)
	for _, resps := range all {
		for _, resp := range resps.Resp {
			if resp.Error != "" {
				log.Errorln(resp.Error)
				continue
			}

			for _, row := range resp.Tabular {
				res = append(res, mapper(resp, row))
			}
		}
	}

	if err == nil && len(res) == 0 {
		err = responseError(all)
	}

	return res, err
}
