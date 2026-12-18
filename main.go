// ee-tunnel — open-source CLI that connects the model engines of a machine (Ollama,
// llama.cpp, vLLM, SGLang, LM Studio, Docker Model Runner) to Entity Enricher.
//
// Source:  https://github.com/TOT-Concept/ee-tunnel
// License: MIT
package main

import (
	"os"

	"github.com/TOT-Concept/ee-tunnel/internal/cli"
)

func main() {
	os.Exit(cli.Run(os.Args[1:], os.Stdout, os.Stderr))
}
