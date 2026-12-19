package ctl

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/url"
	"os"
	"path/filepath"

	"github.com/spf13/cobra"

	"capivaraflow/internal/media"
)

func mediaCmd() *cobra.Command {
	var output string
	cmd := &cobra.Command{
		Use:     "media",
		Aliases: []string{"pictures", "images"},
		Short:   "List, upload and delete the pictures the workspace's apps use",
		Long: `The media library keeps pictures for the workspace's apps (PNG, JPEG, GIF or
WebP, up to 10 MB each). An uploaded picture has an address to put in an
image block, a card or a background; anyone who has the address can see it,
which is what a public app needs.`,
		Example: `  capi app media
  capi app media upload logo.png banner.jpg
  capi app media delete 3f9c...`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := connect()
			if err != nil {
				return err
			}
			var list []media.Item
			if err := c.Do(cmd.Context(), "GET", c.ws("/media"), nil, &list); err != nil {
				return err
			}
			return render(output, list, func(t *table) {
				t.head("NAME", "TYPE", "SIZE", "ADDRESS", "ID", "UPLOADED")
				for _, m := range list {
					t.row(m.Name, m.Type, fmt.Sprintf("%.0f KB", float64(m.Size)/1024), m.URL, m.ID, ago(m.CreatedAt))
				}
			})
		},
	}
	outputFlag(cmd, &output)
	cmd.AddCommand(&cobra.Command{
		Use:     "upload FILE...",
		Aliases: []string{"add"},
		Short:   "Upload pictures and print their addresses",
		Args:    cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := connect()
			if err != nil {
				return err
			}
			for _, file := range args {
				var body bytes.Buffer
				mw := multipart.NewWriter(&body)
				part, err := mw.CreateFormFile("file", filepath.Base(file))
				if err != nil {
					return err
				}
				f, err := os.Open(file)
				if err != nil {
					return err
				}
				_, err = io.Copy(part, io.LimitReader(f, media.MaxFileBytes+1))
				f.Close()
				if err != nil {
					return err
				}
				if err := mw.Close(); err != nil {
					return err
				}
				resp, err := c.Stream(cmd.Context(), "POST", c.ws("/media"), &body, mw.FormDataContentType())
				if err != nil {
					return fmt.Errorf("%s: %w", file, err)
				}
				var it media.Item
				err = json.NewDecoder(resp.Body).Decode(&it)
				resp.Body.Close()
				if err != nil {
					return fmt.Errorf("%s: %w", file, err)
				}
				fmt.Printf("%s uploaded: %s\n", it.Name, it.URL)
			}
			return nil
		},
	})
	cmd.AddCommand(&cobra.Command{
		Use:     "rm ID",
		Aliases: []string{"remove", "delete"},
		Short:   "Delete a picture (apps that show it lose it)",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := connect()
			if err != nil {
				return err
			}
			if err := c.Do(cmd.Context(), "DELETE", c.ws("/media/"+url.PathEscape(args[0])), nil, nil); err != nil {
				return err
			}
			fmt.Println("picture deleted")
			return nil
		},
	})
	return cmd
}
