package deploy

type unitSpec struct {
	Label, Program string
	Arguments      []string
	Directory      string
	Stdout, Stderr string
}
