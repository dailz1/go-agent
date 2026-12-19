#!/usr/bin/env bash
set -euo pipefail

kernel_third_party_modules=$(go list -deps -f \
  '{{with .Module}}{{if not .Main}}{{.Path}}{{end}}{{end}}' \
  ./agent ./llm ./store ./tool | sed '/^$/d' | sort -u)
test -z "$kernel_third_party_modules"

sdk_root_requirement=$(go list -m -f \
  '{{.Path}} {{.Version}} {{if .Indirect}}indirect{{else}}direct{{end}}' \
  github.com/modelcontextprotocol/go-sdk)
test "$sdk_root_requirement" = 'github.com/modelcontextprotocol/go-sdk v1.7.0 direct'

# SDK importers by design: the mcp bridge and the writer satellite's search
# wiring. Kernel closure and the SDK pin are unaffected by this allowlist.
unexpected_sdk_importers=$(go list -test -f \
  '{{.ImportPath}}{{printf "\t"}}{{if .ForTest}}{{.ForTest}}{{else}}-{{end}}{{printf "\t"}}{{join .Imports " "}} {{join .TestImports " "}} {{join .XTestImports " "}}' \
  ./... | awk -F '\t' \
  -v sdk='github.com/modelcontextprotocol/go-sdk' \
  -v allowed='github.com/dailz1/go-agent/mcp github.com/dailz1/go-agent/writer/internal/searchmcp' '
    {
      id = ($2 != "-" ? $2 : $1)
      n = split($3, imports, " ")
      for (i = 1; i <= n; i++) {
        if (imports[i] == sdk || index(imports[i], sdk "/") == 1) {
          ok = 0
          m = split(allowed, roots, " ")
          for (j = 1; j <= m; j++) {
            r = roots[j]
            if (id == r || index(id, r "/") == 1 || id == r "_test" || index(id, r "_test/") == 1) {
              ok = 1
              break
            }
          }
          if (!ok) print $1
          break
        }
      }
    }
  ' | sort -u)
test -z "$unexpected_sdk_importers"
