// Copyright 2026 Chris Molozian, and Midflight Authors.
// Portions Copyright 2023 The Go Authors (see internal/yaml/LICENSE).
// SPDX-License-Identifier: Apache-2.0 AND BSD-3-Clause

// Package internal holds declarations shared between the yaml and yamltext
// packages that must not be part of their public API.
package internal

import "errors"

// NotForPublicUse marks an API as internal. It does not prevent deliberate
// use, but makes accidental use from outside the yaml packages impossible.
type NotForPublicUse struct{}

// AllowInternalUse is the token that package yaml passes to
// yamltext.Internal.Export to get access to the internals of yamltext.
var AllowInternalUse NotForPublicUse

// Sentinel errors shared between yaml and yamltext.
var (
	ErrCycle           = errors.New("encountered a cycle")
	ErrNonNilReference = errors.New("value must be passed as a non-nil pointer reference")
)
