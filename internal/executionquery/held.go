// Package executionquery shares PostgreSQL predicates between execution and
// the private operator metrics that describe its work.
package executionquery

// Held applies to the trigger aliased as t. Match the temporary observations
// in atomsource.Service.observed. A failed manual activation is independent of
// the last published revision. Only a managed binding can hold that revision,
// and a definite refusal must reach admission so the run closes with its denial.
const Held = `(t.lifecycle = 'paused' OR (t.lifecycle = 'active' AND EXISTS (
	SELECT FROM execution_atom_bindings b WHERE b.tenant = t.tenant AND b.trigger_id = t.trigger_id
	AND (b.failure IN ('not_ready','unavailable','changed')
		OR (b.failure = '' AND t.atom_until <= clock_timestamp()))
)))`
