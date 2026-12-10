// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

// Package api holds spawnah's Varlink interface definition.
package api

import _ "embed"

// IDL is the io.spawnah.Project interface.
//
//go:embed io.spawnah.Project.varlink
var IDL string
