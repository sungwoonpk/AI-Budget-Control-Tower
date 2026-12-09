# 0007: Privacy by allow-list, in one place

Status: accepted, milestone 2.

## Decision

For each event and metric the product uses, `internal/otlp/allow.go` lists the attributes that may be stored. Anything
else is dropped before the inbox. An event or metric that is not listed is dropped whole, and counted by reason, never by
name.

## Why

- A deny-list ("never store `prompt`") fails the day a tool adds a field with a different name. Gemini CLI turns prompt
  logging on by default and has several fields that can hold content; new ones will appear.
- One file means one place to review. Adding an attribute is a decision about privacy and needs a test.
- Names in a "dropped" counter come from the sender, so they are never echoed or stored.

## Consequences

- A useful new field is missing until someone adds it on purpose.
- The privacy test feeds every content field we know of, plus an invented one, and fails if any sentinel appears in a
  fact, in a metric or in the dropped reasons. The list of known content fields is only what the test feeds, not what
  protects anything.
- Identity attributes (email, account id, device id, session id) are read from the record and kept as fields on the
  fact, not as attributes. The session id is stored only as a hash.
