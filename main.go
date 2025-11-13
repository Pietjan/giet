package main

import (
	"context"
	"embed"
	"fmt"
	"io/fs"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"text/template"

	"github.com/charmbracelet/huh"
	"github.com/go-git/go-git/v5"
	lua "github.com/yuin/gopher-lua"

	"github.com/urfave/cli/v3"
	"gopkg.in/yaml.v3"
)

//go:embed templates
var templatesFS embed.FS

type Variable struct {
	Name     string   `yaml:"name"`
	Prompt   string   `yaml:"prompt"`
	Default  string   `yaml:"default"`
	Computed bool     `yaml:"computed,omitempty"`
	Options  []string `yaml:"options,omitempty"`
}

type Config struct {
	Variables []Variable `yaml:"variables"`
}

func main() {
	cmd := &cli.Command{
		Name:  "giet",
		Usage: "A lightweight Go project scaffolding tool",
		Commands: []*cli.Command{
			{
				Name:  "new",
				Usage: "Scaffold a new project from a template",
				Arguments: []cli.Argument{
					&cli.StringArg{
						Name:      "template",
						UsageText: "Template to use (name or URL)",
					},
				},
				Flags: []cli.Flag{
					&cli.StringFlag{
						Name:    "dir",
						Aliases: []string{"d"},
						Usage:   "Directory to create the project in",
					},
					&cli.StringFlag{
						Name:  "branch",
						Usage: "Branch to use for remote templates",
					},
					&cli.BoolFlag{
						Name:  "no-git",
						Usage: "Do not initialize a Git repository",
					},
					&cli.BoolFlag{
						Name:  "force",
						Usage: "Overwrite existing files",
					},
				},
				Action: newCommand,
			},
			{
				Name:   "list",
				Usage:  "List available templates",
				Action: listCommand,
			},
			{
				Name:   "info",
				Usage:  "Show metadata about a template",
				Action: infoCommand,
			},
			// Other commands will be added here
		},
	}

	if err := cmd.Run(context.Background(), os.Args); err != nil {
		log.Fatal(err)
	}
}

func newCommand(ctx context.Context, cmd *cli.Command) error {
	templateName := cmd.StringArg("template")
	if templateName == "" {
		templates, err := listTemplates()
		if err != nil {
			return err
		}
		if len(templates) == 0 {
			return fmt.Errorf("no templates available")
		}

		templateSelect := huh.NewSelect[string]().
			Title("Select a template").
			Options(huh.NewOptions(templates...)...).
			Value(&templateName)

		if err := templateSelect.Run(); err != nil {
			return err
		}
	}

	templatePath := filepath.Join("templates", templateName)
	if _, err := fs.Stat(templatesFS, templatePath); err != nil {
		return fmt.Errorf("template %s not found", templateName)
	}

	// Load config
	configPath := filepath.Join(templatePath, "giet.yaml")
	configData, err := fs.ReadFile(templatesFS, configPath)
	if err != nil {
		return err
	}
	var config Config
	if err := yaml.Unmarshal(configData, &config); err != nil {
		return err
	}

	// Gather variables
	var groups []*huh.Group
	keys := make([]string, 0, len(config.Variables))
	vals := make([]string, 0, len(config.Variables))

	for i, v := range config.Variables {
		if v.Computed {
			continue
		}
		keys = append(keys, v.Name)
		vals = append(vals, v.Default)
		if len(v.Options) > 0 {
			groups = append(groups, huh.NewGroup(
				huh.NewSelect[string]().
					Title(v.Prompt).
					Options(huh.NewOptions(v.Options...)...).
					Value(&vals[i]),
			))
		} else {
			groups = append(groups, huh.NewGroup(
				huh.NewInput().
					Title(v.Prompt).
					Value(&vals[i]).
					Placeholder(v.Default),
			))
		}
	}

	var summary string
	for i, k := range keys {
		summary += fmt.Sprintf("\n  - %s: %s", k, vals[i])
	}

	var confirm bool
	groups = append(groups, huh.NewGroup(
		huh.NewNote().Title("Summary").Description(summary),
		huh.NewConfirm().Title("Are you sure").Value(&confirm),
	))

	form := huh.NewForm(groups...)
	if err = form.Run(); err != nil {
		return err
	}

	if !confirm {
		fmt.Println("Aborted.")
		return nil
	}

	vars := make(map[string]any)
	for i, k := range keys {
		vars[k] = vals[i]
	}

	moduleName := vars["Module"].(string)
	dir := cmd.String("dir")
	if dir == "" {
		dir = filepath.Base(moduleName)
	}

	// Run pre-hook if exists
	preHookPath := filepath.Join(templatePath, ".hooks", "pre.lua")
	if _, err := fs.Stat(templatesFS, preHookPath); err == nil {
		if err := runLuaHook(preHookPath, vars); err != nil {
			return fmt.Errorf("pre-hook failed: %v", err)
		}
	}

	// Create directory
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}

	// Render templates
	var created []string
	err = fs.WalkDir(templatesFS, templatePath, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if strings.HasPrefix(d.Name(), ".") {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		relPath, _ := filepath.Rel(templatePath, path)
		if strings.HasSuffix(relPath, ".tmpl") && relPath != "go.mod.tmpl" {
			outPath := strings.TrimSuffix(filepath.Join(dir, relPath), ".tmpl")
			if err := os.MkdirAll(filepath.Dir(outPath), 0755); err != nil {
				return err
			}
			if err := renderTemplateFS(templatesFS, path, outPath, vars); err != nil {
				return err
			}
			created = append(created, outPath)
		}
		return nil
	})
	if err != nil {
		return err
	}

	// Run post-hook if exists
	postHookPath := filepath.Join(templatePath, ".hooks", "post.lua")
	if _, err := fs.Stat(templatesFS, postHookPath); err == nil {
		if err := runLuaHook(postHookPath, vars); err != nil {
			return fmt.Errorf("post-hook failed: %v", err)
		}
	}

	// Initialize Go module
	if err := runCommand(dir, "go", "mod", "init", moduleName); err != nil {
		return err
	}

	// Initialize Git if not disabled
	if !cmd.Bool("no-git") {
		r, err := git.PlainInit(dir, false)
		if err != nil {
			log.Printf("Warning: failed to init git: %v", err)
		} else {
			w, err := r.Worktree()
			if err != nil {
				log.Printf("Warning: failed to get worktree: %v", err)
			} else {
				_, err = w.Add(".")
				if err != nil {
					log.Printf("Warning: failed to add files to git: %v", err)
				} else {
					_, err = w.Commit("Initial commit", &git.CommitOptions{})
					if err != nil {
						log.Printf("Warning: failed to commit: %v", err)
					}
				}
			}
		}
	}
	if len(created) > 0 {
		fmt.Println("Created files:")
		for _, f := range created {
			fmt.Printf("  - %s\n", f)
		}
	}

	fmt.Printf("Project created in %s\n", dir)

	return nil
}

func renderTemplateFS(templateFS fs.FS, templatePath, outputPath string, variables map[string]any) error {
	templateData, err := fs.ReadFile(templateFS, templatePath)
	if err != nil {
		return err
	}
	tmpl, err := template.New(templatePath).Parse(string(templateData))
	if err != nil {
		return err
	}
	out, err := os.Create(outputPath)
	if err != nil {
		return err
	}
	defer out.Close()
	return tmpl.Execute(out, variables)
}

func runCommand(dir, name string, args ...string) error {
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

func runLuaHook(hookName string, variables map[string]any) error {
	hookData, err := templatesFS.ReadFile(hookName)
	if err != nil {
		return err
	}
	L := lua.NewState()
	defer L.Close()

	// Set vars as global table
	varsTable := L.NewTable()
	for k, v := range variables {
		L.SetTable(varsTable, lua.LString(k), lua.LString(fmt.Sprintf("%v", v)))
	}
	L.SetGlobal("vars", varsTable)

	// Run the script
	if err := L.DoString(string(hookData)); err != nil {
		return err
	}

	// Read back vars
	if tbl := L.GetGlobal("vars"); tbl.Type() == lua.LTTable {
		tbl.(*lua.LTable).ForEach(func(k, v lua.LValue) {
			if ks, ok := k.(lua.LString); ok && v.Type() == lua.LTString {
				variables[string(ks)] = string(v.(lua.LString))
			}
		})
	}

	return nil
}

func listCommand(ctx context.Context, cmd *cli.Command) error {
	templates, err := listTemplates()
	if err != nil {
		return err
	}
	fmt.Println("Available templates:")
	for _, template := range templates {
		fmt.Println("-", template)
	}
	return nil
}

func listTemplates() ([]string, error) {
	entries, err := fs.ReadDir(templatesFS, "templates")
	if err != nil {
		return nil, err
	}
	var templates []string
	for _, entry := range entries {
		if entry.IsDir() {
			templates = append(templates, entry.Name())
		}
	}
	return templates, nil
}

func infoCommand(ctx context.Context, cmd *cli.Command) error {
	templateName := cmd.Args().First()
	if templateName == "" {
		return fmt.Errorf("template name is required")
	}

	templatePath := filepath.Join("templates", templateName)
	configPath := filepath.Join(templatePath, ".giet.yaml")
	configData, err := os.ReadFile(configPath)
	if err != nil {
		return err
	}
	var config Config
	if err := yaml.Unmarshal(configData, &config); err != nil {
		return err
	}

	fmt.Printf("Template: %s\n", templateName)
	fmt.Printf("Path: %s\n", templatePath)
	fmt.Println("Variables:")
	for _, v := range config.Variables {
		fmt.Printf("  - %s: %s (default: %s)\n", v.Name, v.Prompt, v.Default)
	}
	return nil
}
