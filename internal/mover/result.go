package mover

// Result holds the outcome of a successful Run.
type Result struct {
	Source                string   `json:"source"`
	Sink                  string   `json:"sink"`
	Matched               []string `json:"matched"`
	DeclarationsRemaining int      `json:"declarations_remaining"`
	Move                  bool     `json:"move"`
	// Attempts: 1 means no commit-time conflict; higher means concurrent
	// writers landed between parse and commit and the pipeline re-ran (ADR-0001).
	Attempts int `json:"attempts"`
}

// PlanResult holds the outcome of a successful batch (plan) Run: one source and
// N sinks, with DeclarationsRemaining/Attempts describing the single N+1-file
// transaction (ADR-0002).
type PlanResult struct {
	Source                string            `json:"source"`
	Splits                []PlanSplitResult `json:"splits"`
	DeclarationsRemaining int               `json:"declarations_remaining"`
	Attempts              int               `json:"attempts"`
	Move                  bool              `json:"move"`
}

// PlanSplitResult is one entry's outcome: the sink written and the declKeys
// that landed in it.
type PlanSplitResult struct {
	Sink    string   `json:"sink"`
	Matched []string `json:"matched"`
}
