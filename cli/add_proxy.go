package cli

import (
	"os"

	"github.com/spf13/cobra"
)

func (o *provisionOptions) addProxy() *cobra.Command {
	return &cobra.Command{Use: addProxyCommand, Short: "Ensure the deployment has one Proxy", Args: cobra.NoArgs, RunE: o.run}
}

func (d *inventory) ensureProxy() {
	if d.find(proxy) == nil {
		d.add(proxy, os.Getenv("PROPELLER_PROXY_ENTITY_NAME"))
	}
}
