package cli

import (
	"github.com/magraef/kiln/internal/apply"
	"github.com/spf13/pflag"
)

type kubeFlags struct {
	kubeconfig  string
	kubeContext string
}

func (f *kubeFlags) bind(fs *pflag.FlagSet) {
	fs.StringVar(&f.kubeconfig, "kubeconfig", "", "Path to kubeconfig file")
	fs.StringVar(&f.kubeContext, "context", "", "Kubeconfig context name")
}

func (f *kubeFlags) client(factory ApplyClientFactory) (*apply.Client, error) {
	return factory(f.kubeconfig, f.kubeContext)
}
