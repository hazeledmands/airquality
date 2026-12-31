// Package supabase embeds the schema migrations, so the app can apply them.
package supabase

import "embed"

//go:embed migrations/*.sql
var Migrations embed.FS
