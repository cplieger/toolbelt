// Command codegen writes the TypeScript types and decoders of the httpapi package's
// answers. Run "go run ./codegen" in internal/testserver after a change of a wire type.
package main

import (
	"context"
	"log"

	"github.com/cplieger/go/wiregen/v3"
	"github.com/cplieger/toolbelt/v3"
	"github.com/cplieger/toolbelt/v3/httpapi"
)

func main() {
	r := wiregen.Registry{Types: []wiregen.Type{
		wiregen.TypeRef[toolbelt.Inventory](),
		wiregen.TypeRef[toolbelt.CatalogInfo](),
		wiregen.TypeRef[toolbelt.Settings](),
		wiregen.TypeRef[httpapi.JobsResponse](),
		wiregen.TypeRef[httpapi.JobResponse](),
		wiregen.TypeRef[httpapi.SearchResponse](),
		wiregen.TypeRef[httpapi.DependentsDetail](),
		wiregen.TypeRef[httpapi.EssentialDetail](),
		wiregen.TypeRef[httpapi.RateLimitDetail](),
	}}
	if err := r.Generate(context.Background(), wiregen.WithTSDir("../../web/src/wire")); err != nil {
		log.Fatal(err)
	}
}
