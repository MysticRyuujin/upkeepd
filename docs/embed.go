package doccontent

import "embed"

//go:embed API.md LLM_GUIDE.md KNOWN_ISSUES.md llms.txt
var Files embed.FS
