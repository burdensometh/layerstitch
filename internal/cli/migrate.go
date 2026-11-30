package cli

func migrate(a invocation, args []string) error {
	f := a.flags()
	dry := f.Bool("dry-run", false, "report planned v1 to v2 object moves without changing files")
	if err := parse(f, args); err != nil {
		return err
	}
	result, err := a.node.MigrateObjects(a.ctx, *dry)
	return a.emit(result, err)
}
