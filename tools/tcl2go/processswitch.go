// SPDX-License-Identifier: GPL-3.0-or-later
// Package main implements the tcl2go tool.
//
// This file handles the simple TCL `switch` form whose branches only assign
// variables (json501's char-escape map). Other switch shapes stay comments.
package main

import (
	"strings"

	"github.com/pijalu/frigolite/tools/tclconvert/tcl"
)

// processSwitch transpiles `switch VALUE { pattern {body} ... default
// {body} }` when every branch body is a single `set` command. json501 uses
// this shape to build the expected JSON escape for each control character;
// the previous infra-comment fallback dropped the assignment and left the
// expected-value expression referring to an undeclared Go variable.
func (tp *transpiler) processSwitch(args []tcl.RawWord) {
	pairs, ok := switchSetPairs(args)
	if !ok {
		tp.processInfraComment("switch", args)
		return
	}
	tp.emitLine("switch %s {", tp.buildStringExpr(args[0].Text))
	tp.indent++
	for _, p := range pairs {
		pattern := strings.TrimSpace(p[0].Text)
		if pattern == "default" {
			tp.emitLine("default:")
		} else {
			tp.emitLine("case %q:", pattern)
		}
		tp.indent++
		tp.processCommands(tcl.ParseCommands(p[1].Text))
		tp.indent--
	}
	tp.indent--
	tp.emitLine("}")
}

// switchSetPairs validates a switch body and returns its pattern/body pairs.
// Only single-`set` branches are safe to inline: they cannot open a new Go
// scope or depend on TCL fall-through.
func switchSetPairs(args []tcl.RawWord) ([][]tcl.RawWord, bool) {
	if len(args) != 2 || !args[1].Braced {
		return nil, false
	}
	pairs := tcl.ParseCommands(args[1].Text)
	if len(pairs) == 0 {
		return nil, false
	}
	for _, p := range pairs {
		if len(p) != 2 || !p[1].Braced {
			return nil, false
		}
		body := tcl.ParseCommands(p[1].Text)
		if len(body) != 1 || len(body[0]) == 0 || body[0][0].Text != "set" {
			return nil, false
		}
	}
	return pairs, true
}
