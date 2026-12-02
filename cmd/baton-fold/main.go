// baton-fold: Claude Code 와 Anthropic API 사이에서 대화 구간을 요약으로 접는 로컬 프록시 (orca-baton, 실험 기능).
package main

import (
	"os"

	"github.com/juunghyun/orca-baton/internal/fold"
)

func main() { os.Exit(fold.Main(os.Args)) }
