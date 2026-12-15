package field

type Builder struct{}

func String(string) *Builder               { return nil }
func Enum(string) *Builder                 { return nil }
func (b *Builder) Default(string) *Builder { return b }
func (b *Builder) GoType(any) *Builder     { return b }
func (b *Builder) NotEmpty() *Builder      { return b }
