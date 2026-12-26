package cli

// Collections sub-commands — manage namespaces inside one chromem store.
//
//	houkai collections list           List collections with memory counts.
//	houkai collections create NAME    Create an empty collection.
//	houkai collections delete NAME    Delete a collection and its memories.
//	houkai collections copy SRC DST   Copy memories (with embeddings) SRC → DST.

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"

	"github.com/nexusriot/ai-houkai-go/internal/memory"
	"github.com/nexusriot/ai-houkai-go/internal/sidecar"
	"github.com/spf13/cobra"
)

func newCollectionsCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "collections",
		Short: "Manage collections (namespaces) in the store",
	}
	cmd.AddCommand(
		newCollectionsListCmd(),
		newCollectionsCreateCmd(),
		newCollectionsDeleteCmd(),
		newCollectionsCopyCmd(),
	)
	return cmd
}

func newCollectionsListCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List all collections in the store with their memory counts",
		RunE: func(cmd *cobra.Command, _ []string) error {
			backend := backendFromCtx(cmd.Context())
			active := cfgFromCtx(cmd.Context()).Collection

			counts := backend.ListCollections()
			names := make([]string, 0, len(counts))
			for n := range counts {
				names = append(names, n)
			}
			sort.Strings(names)

			if fmtFromCtx(cmd.Context()) == FormatJSON {
				type row struct {
					Name   string `json:"name"`
					Count  int    `json:"count"`
					Active bool   `json:"active"`
				}
				rows := make([]row, len(names))
				for i, n := range names {
					rows[i] = row{Name: n, Count: counts[n], Active: n == active}
				}
				b, _ := json.MarshalIndent(rows, "", "  ")
				fmt.Println(string(b))
				return nil
			}

			fmt.Printf("%-30s  %8s  %s\n", "COLLECTION", "MEMORIES", "")
			for _, n := range names {
				star := ""
				if n == active {
					star = "*"
				}
				fmt.Printf("%-30s  %8d  %s\n", n, counts[n], star)
			}
			return nil
		},
	}
}

func newCollectionsCreateCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "create <name>",
		Short: "Create an empty collection",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			backend := backendFromCtx(cmd.Context())
			name := args[0]
			if backend.HasCollection(name) {
				return fmt.Errorf("collection %q already exists", name)
			}
			if err := backend.CreateCollection(name); err != nil {
				return err
			}
			fmt.Printf("Created collection %q.\n", name)
			return nil
		},
	}
}

func newCollectionsDeleteCmd() *cobra.Command {
	var yes bool
	cmd := &cobra.Command{
		Use:   "delete <name>",
		Short: "Delete a collection and every memory in it (irreversible)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			backend := backendFromCtx(cmd.Context())
			name := args[0]
			if !backend.HasCollection(name) {
				return fmt.Errorf("collection %q not found", name)
			}
			if name == cfgFromCtx(cmd.Context()).Collection {
				return fmt.Errorf("refusing to delete the active collection %q — switch with --collection first", name)
			}
			count := backend.ListCollections()[name]
			if !yes && !Confirm(fmt.Sprintf("Delete collection %q (%d memories)?", name, count)) {
				fmt.Println("Aborted.")
				return nil
			}
			if err := backend.DeleteCollection(name); err != nil {
				return err
			}
			path := cfgFromCtx(cmd.Context()).StorePath
			memory.DeleteEmbedderRecord(path, name)
			if err := memory.DeleteLinkIndexRecord(path, name); err != nil {
				return err
			}
			if err := memory.DeleteLedger(path, name); err != nil {
				return err
			}
			if err := os.Remove(memory.AutolinksPath(path, name)); err != nil && !os.IsNotExist(err) {
				return err
			}
			if err := os.Remove(memory.CorecallPath(path, name)); err != nil && !os.IsNotExist(err) {
				return err
			}
			if err := os.Remove(memory.RecallsPath(path, name)); err != nil && !os.IsNotExist(err) {
				return err
			}
			// And whatever else is kept beside the store for this collection
			// alone (entities, wake-up snapshot, run history, its locks): the
			// registry of such files is what knows, so a kind added there is
			// removed here without this command hearing of it.
			for _, f := range sidecar.Inventory(path, []string{name}) {
				if f.Collection == "" {
					continue
				}
				if err := os.Remove(f.Path); err != nil && !os.IsNotExist(err) {
					return err
				}
			}
			fmt.Printf("Deleted collection %q (%d memories).\n", name, count)
			return nil
		},
	}
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "Skip confirmation")
	return cmd
}

// copyIfMissing copies a file that exists to a place where none does.
func copyIfMissing(src, dst string) error {
	data, err := os.ReadFile(src)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	f, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if os.IsExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	return errors.Join(err, f.Close())
}

func newCollectionsCopyCmd() *cobra.Command {
	var yes bool
	cmd := &cobra.Command{
		Use:   "copy <src> <dst>",
		Short: "Copy all memories (embeddings included — no re-embedding) SRC → DST",
		Long: `Copy all memories (embeddings included — no re-embedding) SRC → DST.

DST is created if missing; existing DST ids are overwritten.`,
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			backend := backendFromCtx(cmd.Context())
			src, dst := args[0], args[1]
			if !backend.HasCollection(src) {
				return fmt.Errorf("collection %q not found", src)
			}
			if src == dst {
				return fmt.Errorf("SRC and DST are the same collection")
			}
			counts := backend.ListCollections()
			total := counts[src]
			if total == 0 {
				fmt.Printf("Collection %q is empty — nothing to copy.\n", src)
				return nil
			}
			path := cfgFromCtx(cmd.Context()).StorePath
			if counts[dst] > 0 {
				if have, want, differ := memory.EmbeddersDiffer(path, dst, src); differ {
					return fmt.Errorf("refusing to mix embedders: %q holds %q vectors and %q holds %q",
						dst, have, src, want)
				}
			}
			if !yes && !Confirm(fmt.Sprintf("Copy %d memories %q → %q?", total, src, dst)) {
				fmt.Println("Aborted.")
				return nil
			}
			copied, err := backend.CopyCollection(cmd.Context(), src, dst)
			if err != nil {
				return err
			}
			// The vectors were copied, not recomputed, so the record of which
			// model wrote them has to travel with them.
			memory.CopyEmbedderRecord(path, src, dst)
			id, err := backend.CollectionID(dst, true)
			if err != nil {
				return err
			}
			if err := memory.CopyLedger(path, src, dst, id); err != nil {
				return err
			}
			for _, locate := range []func(string, string) string{memory.AutolinksPath, memory.CorecallPath, memory.EntityRegistryPath} {
				if err := copyIfMissing(locate(path, src), locate(path, dst)); err != nil {
					return err
				}
			}
			fmt.Printf("Copied %d memories %q → %q.\n", copied, src, dst)
			return nil
		},
	}
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "Skip confirmation")
	return cmd
}
