# any-agents-matrix-connector

Connects Matrix rooms to agent sessions of a `SessionPool`. One Go binary, `any-agents-matrix-connector`, built without CGO and configured by custom resources; it keeps no database.

## Use

    any-agents-matrix-connector serve     # run the service
    any-agents-matrix-connector version

Settings are environment variables; `internal/config/config.go` lists them with their defaults. A missing or wrong one ends the process with exit code 78 and a message that names the variable, never its value. A wrong command line exits 2.

## Licence

Apache-2.0, see `LICENSE`.
