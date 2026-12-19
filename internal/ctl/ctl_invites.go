package ctl

import (
	"fmt"
	"net/url"
	"time"

	"github.com/spf13/cobra"

	"capivaraflow/internal/domain"
)

func invitesCmd() *cobra.Command {
	var output string
	cmd := &cobra.Command{
		Use:     "invites",
		Aliases: []string{"invite"},
		Short:   "List and cancel invites: single-use links to create an account (instance administrators)",
		Long: `An invite is a link that lets one person create their own account, with a
workspace of their own. No e-mail is sent: the administrator hands the link
over. Making one needs a person: in the panel (Settings), or on the server
with "capi local user invite".`,
		Example: `  capi admin invite
  capi admin invite delete 01a2...`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := connect()
			if err != nil {
				return err
			}
			var list []domain.Invite
			if err := c.Do(cmd.Context(), "GET", "/invites", nil, &list); err != nil {
				return err
			}
			return render(output, list, func(t *table) {
				t.head("ID", "FOR", "STATE", "CREATED")
				for _, i := range list {
					state := "open until " + i.ExpiresAt.Local().Format("2006-01-02")
					switch {
					case i.UsedAt != nil:
						state = "used by " + i.UsedBy
					case !i.Open(time.Now()):
						state = "expired"
					}
					t.row(i.ID, i.Label, state, ago(i.CreatedAt))
				}
			})
		},
	}
	outputFlag(cmd, &output)
	cmd.AddCommand(&cobra.Command{
		Use:     "rm ID",
		Aliases: []string{"remove", "delete", "cancel"},
		Short:   "Cancel an invite (its link stops working)",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := connect()
			if err != nil {
				return err
			}
			if err := c.Do(cmd.Context(), "DELETE", "/invites/"+url.PathEscape(args[0]), nil, nil); err != nil {
				return err
			}
			fmt.Println("Invite cancelled.")
			return nil
		},
	})
	return cmd
}
