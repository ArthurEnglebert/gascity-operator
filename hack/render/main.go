// Command render prints the rendering of a kustomization directory:
//
//	go run ./hack/render config/default > dist/install.yaml
package main

import (
	"fmt"
	"os"

	"github.com/gastownhall/gascity-operator/internal/render"
)

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: render <kustomization dir>")
		os.Exit(2)
	}
	out, err := render.Render(os.Args[1])
	if err != nil {
		fmt.Fprintln(os.Stderr, "render:", err)
		os.Exit(1)
	}
	os.Stdout.Write(out)
}
