package mover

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

type PlanResult struct {
	Source                string            `json:"source"`
	Splits                []PlanSplitResult `json:"splits"`
	DeclarationsRemaining int               `json:"declarations_remaining"`
	Attempts              int               `json:"attempts"`
	Move                  bool              `json:"move"`
}

type PlanSplitResult struct {
	Sink    string   `json:"sink"`
	Matched []string `json:"matched"`
}
