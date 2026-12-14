package sample

import "github.com/samber/lo"

type item struct {
	name   string
	amount int
	flag   *bool
}

func oneStepMap(items []item) []string {
	return lo.Map(items, func(i item, _ int) string { return i.name })
}

func oneStepMapAcrossLines(items []item) []string {
	return lo.Map(items, func(i item, _ int) string {
		return i.name
	})
}

func adaptersAreFine(ids []string, flag *bool) (*[]string, bool) {
	return lo.ToPtr(lo.Uniq(ids)), lo.FromPtr(flag)
}

func reshaperOverOneStepIsFine(items []item) []string {
	return lo.Uniq(lo.Map(items, func(i item, _ int) string { return i.name }))
}

func oneStepOverReshaperIsFine(names []string) []string {
	return lo.Map(lo.Uniq(names), func(n string, _ int) string { return n + "!" })
}

func adapterInsideLiteralIsFine(items []item) []item {
	return lo.Filter(items, func(i item, _ int) bool { return lo.FromPtr(i.flag) })
}

func oneStepReduce(items []item) int {
	return lo.Reduce(items, func(sum int, i item, _ int) int { return sum + i.amount }, 0)
}

func twoStatements(items []item) []string {
	return lo.Map(items, func(i item, _ int) string { // want "CL009: `lo.Map` hides several statements in its function literal; write the loop so each step is its own line \\(lines \\d+-\\d+\\)"
		label := i.name
		return label + "!"
	})
}

func branchInsideLiteral(items []item) []string {
	return lo.Map(items, func(i item, _ int) string { // want "CL009: `lo.Map` hides several statements and a branch in its function literal; write the loop so each step is its own line \\(lines \\d+-\\d+\\)"
		if i.amount > 0 {
			return i.name
		}
		return ""
	})
}

func nestedCollectionCalls(items []item) []string {
	return lo.Map(lo.Filter(items, func(i item, _ int) bool { return i.amount > 0 }), func(i item, _ int) string { return i.name }) // want "CL009: `lo.Map` is fed by `lo.Filter`; name the intermediate result, or write one loop"
}

func loCallInsideLiteral(groups [][]item) [][]string {
	return lo.Map(groups, func(g []item, _ int) []string { return lo.Map(g, func(i item, _ int) string { return i.name }) }) // want "CL009: `lo.Map` calls `lo.Map` inside its function literal"
}

func explicitTypeArguments(items []item) []string {
	return lo.Map[item, string](items, func(i item, _ int) string { // want "CL009: `lo.Map` hides several statements in its function literal; write the loop so each step is its own line \\(lines \\d+-\\d+\\)"
		label := i.name
		return label
	})
}

func suppressedWithReason(items []item) []string {
	//lint:ignore CL009 the two statements are a rename and a return; a loop reads worse here
	return lo.Map(items, func(i item, _ int) string {
		label := i.name
		return label
	})
}
