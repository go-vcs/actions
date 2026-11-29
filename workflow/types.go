// Package workflow parses GitHub Actions workflow files into typed Go values,
// under hard bounds on size, depth and YAML alias expansion. It has no forge
// knowledge and runs nothing.
//
// Every string that may carry a ${{ }} expression is kept raw (and checked
// for expression syntax at parse time); evaluating them is the planner's and
// the runner's job.
package workflow

// Workflow is a parsed workflow file.
type Workflow struct {
	// Size is the byte length of the YAML text the workflow was parsed from: the
	// unit a planner scales its work budget by (0 for a hand-built workflow).
	Size        int
	Name        string
	RunName     string
	On          map[string]*Event // keyed by event name (push, pull_request, ...)
	OnOrder     []string
	Env         map[string]string
	Permissions *Permissions
	Concurrency *Concurrency
	Defaults    Defaults
	Jobs        map[string]*Job
	JobOrder    []string // declaration order
}

// Event is the configuration of one trigger. Filters hold glob patterns.
type Event struct {
	Types          []string
	Branches       []string
	BranchesIgnore []string
	Tags           []string
	TagsIgnore     []string
	Paths          []string
	PathsIgnore    []string
	Workflows      []string          // workflow_run
	Crons          []string          // schedule
	Inputs         map[string]*Input // workflow_dispatch, workflow_call
	InputOrder     []string          // declaration order of Inputs
	Line           int
}

// Input is a workflow_dispatch or workflow_call input.
type Input struct {
	Description string
	Required    bool
	Default     string
	HasDefault  bool
	Type        string
	Options     []string
}

// Permissions is either a blanket ("read-all", "write-all", "") or a scope map.
type Permissions struct {
	All    string            // "read-all", "write-all" or ""
	Scopes map[string]string // scope -> read | write | none
}

// Concurrency groups runs; Group may hold expressions.
type Concurrency struct {
	Group            string
	CancelInProgress string // "true", "false" or an expression
}

// Defaults are the run defaults.
type Defaults struct {
	Shell            string
	WorkingDirectory string
}

// Job is one job. Expression-capable fields are raw strings.
type Job struct {
	ID              string
	Name            string
	RunsOn          []string // labels; one element may be an expression
	RunsOnGroup     string
	Needs           []string
	If              string
	Env             map[string]string
	Outputs         map[string]string
	Strategy        *Strategy
	Steps           []*Step
	TimeoutMinutes  string // number or expression, raw
	ContinueOnError string // true, false or an expression, raw
	Container       *Container
	Services        map[string]*Container
	ServiceOrder    []string
	Permissions     *Permissions
	Concurrency     *Concurrency
	Defaults        Defaults
	Environment     string
	Uses            string            // reusable workflow call
	With            map[string]string // reusable workflow inputs
	Secrets         map[string]string // reusable workflow secrets; "inherit" in SecretsInherit
	SecretsInherit  bool
	Line            int
}

// Strategy is a job's strategy.
type Strategy struct {
	Matrix      *Matrix
	FailFast    string // "", "true", "false" or an expression
	MaxParallel string // "" or a number or an expression
	Line        int
}

// Matrix is a strategy.matrix. Expr is set when the whole matrix (or an axis)
// is a ${{ }} expression to be evaluated by the planner.
type Matrix struct {
	Expr        string           // whole matrix is an expression
	Axes        map[string][]any // axis -> values
	AxisExprs   map[string]string
	AxisOrder   []string
	Include     []map[string]any
	Exclude     []map[string]any
	IncludeExpr string
	ExcludeExpr string
}

// Step is one step: exactly one of Uses and Run is set.
type Step struct {
	ID               string
	Name             string
	If               string
	Uses             string
	Run              string
	Shell            string
	WorkingDirectory string
	With             map[string]string
	WithOrder        []string
	Env              map[string]string
	TimeoutMinutes   string
	ContinueOnError  string
	Line             int
}

// Container describes a job container or a service container: data only.
type Container struct {
	Image       string
	Credentials *Credentials
	Env         map[string]string
	Ports       []string
	Volumes     []string
	Options     string
}

// Credentials for a registry. The password is redacted by String, GoString,
// and JSON/text marshalling, so a dump of a workflow never carries it.
type Credentials struct {
	Username string
	Password string
}

const redacted = "***"

// String redacts the password.
func (c Credentials) String() string {
	return "Credentials{Username:" + c.Username + " Password:" + redacted + "}"
}

// GoString redacts the password.
func (c Credentials) GoString() string { return c.String() }

// MarshalJSON redacts the password.
func (c Credentials) MarshalJSON() ([]byte, error) {
	return []byte(`{"username":` + quote(c.Username) + `,"password":"` + redacted + `"}`), nil
}

// MarshalText redacts the password.
func (c Credentials) MarshalText() ([]byte, error) { return []byte(c.String()), nil }
