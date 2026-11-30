package cli

import (
	"layerstitch/catalog"
)

func migrate(a invocation, args []string) error {
	f := a.flags()
	dry := f.Bool("dry-run", false, "report roots still using the historical v1 inventory")
	if err := parse(f, args); err != nil {
		return err
	}
	result, err := a.node.Migrate(a.ctx, *dry)
	return a.emit(result, err)
}

func viewPages(a invocation, args []string) error {
	f := a.flags()
	token := f.String("token", "", "active view token")
	page := f.Int("page", -1, "print the verified entries of this page index")
	if err := parse(f, args); err != nil {
		return err
	}
	if !catalog.ValidToken(*token) {
		return invalid("invalid -token")
	}
	if *page >= 0 {
		result, err := a.node.ViewService().Page(a.ctx, *token, *page)
		return a.emit(result, err)
	}
	result, err := a.node.ViewService().Pages(a.ctx, *token)
	return a.emit(result, err)
}
