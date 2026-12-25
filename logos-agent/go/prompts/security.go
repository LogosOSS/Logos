package prompts

import _ "embed"

//go:embed security-analysis.txt
var SecurityAnalysis string

//go:embed security-remediation.txt
var SecurityFix string

//go:embed security-fleet.txt
var SecurityFleet string
