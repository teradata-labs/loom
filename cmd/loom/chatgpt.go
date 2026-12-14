// Copyright 2026 Teradata
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"fmt"
	"time"

	"github.com/pkg/browser"
	"github.com/spf13/cobra"
	"github.com/teradata-labs/loom/pkg/llm/chatgpt"
)

func newChatGPTCommand() *cobra.Command {
	var profile string
	cmd := &cobra.Command{Use: "chatgpt", Short: "Connect a local ChatGPT plan to Loom"}
	cmd.PersistentFlags().StringVar(&profile, "profile", "default", "Local ChatGPT account profile (shared with looms)")
	cmd.AddCommand(&cobra.Command{Use: "login", Short: "Continue with ChatGPT in your browser", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		a, err := chatgpt.NewAuth(profile)
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(cmd.Context(), 5*time.Minute)
		defer cancel()
		if _, err := fmt.Fprintln(cmd.OutOrStdout(), "Opening ChatGPT sign-in. Approve plan usage in your browser. This consumes your ChatGPT allowance."); err != nil {
			return err
		}
		if err = a.Login(ctx, browser.OpenURL); err != nil {
			return err
		}
		email, _, _, err := a.Account(ctx)
		if err == nil {
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "ChatGPT connected: %s (profile %s)\n", email, profile)
		}
		return err
	}})
	cmd.AddCommand(&cobra.Command{Use: "status", Short: "Show the local account without exposing tokens", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		a, err := chatgpt.NewAuth(profile)
		if err != nil {
			return err
		}
		email, id, signedIn, err := a.Account(cmd.Context())
		if err == nil {
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "Profile: %s\nAccount: %s\nRegistration: %s\nCredentials present: %t\n", profile, email, id, signedIn)
		}
		return err
	}})
	cmd.AddCommand(&cobra.Command{Use: "logout", Short: "Revoke the renewable session and clear local tokens", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		a, err := chatgpt.NewAuth(profile)
		if err != nil {
			return err
		}
		if err = a.Logout(cmd.Context()); err != nil {
			return err
		}
		_, err = fmt.Fprintln(cmd.OutOrStdout(), "ChatGPT signed out.")
		return err
	}})
	cmd.AddCommand(&cobra.Command{Use: "models", Short: "List models available to this ChatGPT account", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		c, err := chatgpt.NewClient(chatgpt.Config{Profile: profile, Model: "catalog"})
		if err != nil {
			return err
		}
		models, err := c.Models(cmd.Context())
		if err != nil {
			return err
		}
		for _, m := range models {
			if _, err := fmt.Fprintf(cmd.OutOrStdout(), "%s\t%s\n", m.Slug, m.DisplayName); err != nil {
				return err
			}
		}
		return nil
	}})
	return cmd
}
func init() { rootCmd.AddCommand(newChatGPTCommand()) }
