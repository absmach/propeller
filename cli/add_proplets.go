package cli

import (
	"fmt"

	"github.com/spf13/cobra"
)

func (o *provisionOptions) addProplets() *cobra.Command {
	cmd := &cobra.Command{Use: addPropletsCommand, Short: "Ensure at least --total numbered Proplet slots", Args: cobra.NoArgs, RunE: o.run}
	cmd.Flags().IntVar(&o.total, "total", 0, "Desired total, including existing slots (safe to repeat)")

	return cmd
}

func (d *inventory) ensureProplets(total int) {
	for i := 1; i <= total; i++ {
		label := fmt.Sprintf("proplet-%d", i)
		if d.find(label) == nil {
			d.add(label, "")
		}
	}
}
