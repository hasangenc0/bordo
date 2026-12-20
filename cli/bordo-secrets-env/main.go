// Command bordo-secrets-env starts a service with its secrets taken from the local encrypted store
// (SECRETS_BACKEND=local). bordo-entrypoint runs it where it would otherwise run Varlock:
//
//	bordo-secrets-env [--schema FILE] [--store FILE] [--key FILE] -- COMMAND [ARGS...]
//
// The variables come from the service's own schema, so only that service's secrets are exported.
package main

import (
	"flag"
	"fmt"
	"os"

	"github.com/hasangenc0/bordo/cli/internal/localvault"
)

func main() {
	schema := flag.String("schema", "/etc/bordo/service.env.schema", "the service's varlock schema (lists which secrets it reads)")
	store := flag.String("store", "/run/secrets/bordo_vault", "the encrypted store")
	key := flag.String("key", "/run/secrets/bordo_vault_key", "the master key file")
	flag.Parse()
	if err := localvault.Exec(*schema, *store, *key, flag.Args()); err != nil {
		fmt.Fprintln(os.Stderr, "bordo-secrets-env:", err)
		os.Exit(1)
	}
}
