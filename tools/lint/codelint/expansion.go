package codelint

import (
	"go/ast"
	"go/types"
	"reflect"
	"strings"
)

const codeExpansion = "CL012"

func (c *checker) checkExpansion() {
	pkg := c.packagePath()
	if pkg != "internal/api/dto" && pkg != "internal/types" {
		return
	}

	for _, file := range c.pass.Files {
		if c.isTestFile(file) || isGenerated(file) {
			continue
		}
		for node := range ast.Preorder(file) {
			spec, ok := node.(*ast.TypeSpec)
			if !ok || !spec.Name.IsExported() {
				continue
			}
			name := spec.Name.Name
			if !strings.HasSuffix(name, "Request") && !strings.HasSuffix(name, "Filter") {
				continue
			}
			if fields, ok := c.pass.TypesInfo.TypeOf(spec.Type).(*types.Struct); ok {
				c.checkExpansionFields(fields)
			}
		}
	}
}

func (c *checker) checkExpansionFields(fields *types.Struct) {
	for i := range fields.NumFields() {
		field := fields.Field(i)
		if !field.Exported() || !isExpansionTag(reflect.StructTag(fields.Tag(i))) {
			continue
		}
		enum := expansionEnum(field.Type(), c.pass.Pkg)
		if enum == nil {
			continue
		}
		c.report(field.Pos(), codeExpansion, "%s defines separate expansion values. Use types.ExpandableField or the existing query filter", enum.Name())
	}
}

func isExpansionTag(tag reflect.StructTag) bool {
	for _, key := range []string{"json", "form"} {
		name, _, _ := strings.Cut(tag.Get(key), ",")
		if name == "expand" || name == "include" {
			return true
		}
	}
	return false
}

// Only a local set of choices competes with the registry. A named string
// without constants can carry a raw query parameter.
func expansionEnum(t types.Type, pkg *types.Package) *types.TypeName {
	switch v := types.Unalias(t).(type) {
	case *types.Pointer:
		return expansionEnum(v.Elem(), pkg)
	case *types.Slice:
		return expansionEnum(v.Elem(), pkg)
	case *types.Named:
		if v.Obj().Pkg() != pkg || !types.Identical(v.Underlying(), types.Typ[types.String]) {
			return nil
		}
		if isTypesPackage(pkg.Path()) && v.Obj().Name() == "ExpandableField" {
			return nil
		}
		if hasEnumConstants(v) {
			return v.Obj()
		}
	}
	return nil
}
