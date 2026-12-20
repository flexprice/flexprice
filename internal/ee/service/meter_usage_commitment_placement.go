package service

import (
	"context"
	"slices"
	"sort"
	"time"

	"github.com/flexprice/flexprice/internal/domain/billingterm"
	"github.com/flexprice/flexprice/internal/domain/events"
	"github.com/flexprice/flexprice/internal/domain/price"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
)

// billedWindow is what a line billed in one display window of a billing period.
type billedWindow struct {
	start  time.Time
	billed types.CommitmentInfo
}

// billedCharge is one charge of a breakdown: its amount and quantity. Utilized and overage follow usage; the true-up is
// unused capacity, which follows none.
type billedCharge struct {
	amount   func(*types.CommitmentInfo) *decimal.Decimal
	quantity func(*types.CommitmentInfo) *decimal.Decimal
	trueUp   bool
}

const (
	utilizedCharge = iota
	overageCharge
	trueUpCharge
)

// billedCharges are indexed by utilizedCharge, overageCharge and trueUpCharge.
var billedCharges = [...]billedCharge{
	utilizedCharge: {
		amount:   func(i *types.CommitmentInfo) *decimal.Decimal { return &i.ComputedCommitmentUtilizedAmount },
		quantity: func(i *types.CommitmentInfo) *decimal.Decimal { return &i.ComputedCommitmentUtilizedQuantity },
	},
	overageCharge: {
		amount:   func(i *types.CommitmentInfo) *decimal.Decimal { return &i.ComputedOverageAmount },
		quantity: func(i *types.CommitmentInfo) *decimal.Decimal { return &i.ComputedOverageQuantity },
	},
	trueUpCharge: {
		amount:   func(i *types.CommitmentInfo) *decimal.Decimal { return &i.ComputedTrueUpAmount },
		quantity: func(i *types.CommitmentInfo) *decimal.Decimal { return &i.ComputedTrueUpQuantity },
		trueUp:   true,
	},
}

// carriesCharge reports whether info bills or counts anything.
func carriesCharge(info *types.CommitmentInfo) bool {
	return !info.CommittedQuantity.IsZero() || !info.CommittedAmount.IsZero() || lo.SomeBy(billedCharges[:], func(c billedCharge) bool {
		return !c.amount(info).IsZero() || !c.quantity(info).IsZero()
	})
}

// commitmentLine keys what one commitment drew from one line.
type commitmentLine struct {
	commitmentID string
	lineID       string
}

// windowPlacer lays what a period's window commitments bill each line on the display windows the waterfall drew it in:
// utilized where usage was taken, overage where it was left, true-up where capacity went unused.
type windowPlacer struct {
	currency string
	grain    types.WindowSize                     // the request's window size; empty places nothing
	end      time.Time                            // the range's end in the period; buckets from it on are not billed yet
	starts   []time.Time                          // display window starts, ascending; end stands for the buckets past it
	lines    map[string]bool                      // line item IDs a window commitment bills
	used     map[commitmentLine][]decimal.Decimal // per display window
	unused   map[string][]decimal.Decimal         // by commitment ID
	covered  map[string][]decimal.Decimal         // usage left where a commitment covers, by line item ID
	plain    map[string][]decimal.Decimal         // usage left where none does
	placed   map[string][]types.CommitmentInfo    // by line item ID, per display window
	unplaced map[string]bool                      // lines with a charge that no window drew

	capacityByLine map[string]types.WindowCapacity

	// What unused, covered and plain bill per display window: amounts follow these, quantities the units.
	unusedValue  map[string][]decimal.Decimal
	coveredValue map[string][]decimal.Decimal
	plainValue   map[string][]decimal.Decimal
}

// newWindowPlacer cuts the buckets of b's window stacks into display windows of window, coarsened to the bucket as
// analytics points are. Buckets from period's end on, the rest of a projected open period, are set apart as beyond.
func newWindowPlacer(
	ctx context.Context,
	l *commitmentLoader,
	b *commitmentBilling,
	window types.WindowSize,
	anchor *time.Time,
	period types.Period,
	instalments map[string][]*billingterm.Instalment,
) *windowPlacer {
	p := &windowPlacer{
		currency: l.sub.Currency,
		grain:    window,
		end:      period.End,
		lines:    map[string]bool{},
		used:     map[commitmentLine][]decimal.Decimal{},
		unused:   map[string][]decimal.Decimal{},
		covered:  map[string][]decimal.Decimal{},
		plain:    map[string][]decimal.Decimal{},
		placed:   map[string][]types.CommitmentInfo{},
		unplaced: map[string]bool{},

		capacityByLine: map[string]types.WindowCapacity{},
		unusedValue:    map[string][]decimal.Decimal{},
		coveredValue:   map[string][]decimal.Decimal{},
		plainValue:     map[string][]decimal.Decimal{},
	}
	keyOf := make([][]time.Time, len(b.stacks))
	for si, stack := range b.stacks {
		if stack.Measurement != types.CommitmentMeasurementWindow || len(stack.Commitments) == 0 {
			continue
		}

		windows := newPointWindows(window.Max(l.scopeByCommitment[stack.Commitments[0].ID].bucket), anchor)
		keyOf[si] = make([]time.Time, len(stack.Windows))
		for w, t := range stack.Windows {
			keyOf[si][w] = period.End
			if t.Before(period.End) {
				keyOf[si][w] = windows.startOf(maxTime(t, period.Start))
			}
		}

		for _, line := range stack.Lines {
			p.lines[line.Item.ID] = true
		}
	}

	p.starts = lo.Uniq(slices.Concat(keyOf...))
	slices.SortFunc(p.starts, time.Time.Compare)
	index := make(map[time.Time]int, len(p.starts))
	for i, start := range p.starts {
		index[start] = i
	}

	trueUps := map[string]decimal.Decimal{}
	for _, line := range b.lines {
		if types.CommitmentLineKind(line.Metadata[types.MetadataKeyCommitmentLineKind]) == types.CommitmentLineTrueUp {
			trueUps[lo.FromPtr(line.CommitmentID)] = line.Amount
		}
	}

	r := lineRenderer{cost: func(pr *price.Price, qty decimal.Decimal) decimal.Decimal {
		return l.priceSvc.CalculateCost(ctx, pr, qty)
	}}
	for si, stack := range b.stacks {
		if keyOf[si] == nil {
			continue
		}

		at := func(w int) int { return index[keyOf[si][w]] }
		alloc := b.allocs[si]
		for ci, sc := range stack.Commitments {
			got := alloc.Commitments[ci]
			bucket := l.scopeByCommitment[sc.ID].bucket
			costs := l.allocateInstalments(sc, stack.Windows, bucket, period.End, instalments[sc.ID])
			for _, take := range got.Takes {
				key := commitmentLine{commitmentID: sc.ID, lineID: sc.Lines[take.Line].Item.ID}
				k := at(take.Window)
				addWeight(p.used, key, len(p.starts), k, take.Usage)
				cost := costs.take(sc.PoolOf[take.Window], take.Usage)
				p.addCapacity(key.lineID, k, stack.Type, take.Usage, decimal.Zero, cost)
			}

			// Each window of a window stack holds a pool of its own, so what a pool kept is its window's unused capacity.
			for w, pool := range sc.PoolOf {
				if pool == noPool {
					continue
				}
				k := at(w)
				unused := got.PoolsLeft[pool]
				addWeight(p.unused, sc.ID, len(p.starts), k, unused)
				if unused.IsPositive() && p.starts[k].Before(p.end) {
					end := nextBucketStart(stack.Windows[w], bucket, anchor)
					p.placeUnused(sc, stack.Type, got.UsedByLine, end, k, unused, costs.take(pool, unused))
				}
			}

			p.unusedValue[sc.ID] = p.trueUpValue(l, sc, keyOf[si], trueUps[sc.ID])
		}

		for li, line := range stack.Lines {
			for w, left := range alloc.Overage[li] {
				if !left.IsPositive() {
					continue
				}

				covered := stack.covers(line, w)
				units, value := p.plain, p.plainValue
				if covered {
					units, value = p.covered, p.coveredValue
				}

				// As overageLines bills it: each window of a quantity line priced per window at its own margin, an overage
				// price once for all.
				billed := left
				if stack.Type == types.COMMITMENT_TYPE_QUANTITY && line.PerWindow && !(covered && line.OveragePrice != nil) {
					billed = r.marginalCost(line.Price, line.Usage[w], left)
				}

				addWeight(units, line.Item.ID, len(p.starts), at(w), left)
				addWeight(value, line.Item.ID, len(p.starts), at(w), billed)
			}
		}
	}

	return p
}

type poolCosts []struct {
	remaining decimal.Decimal
	cost      decimal.Decimal
}

// Every active bucket reserves the same capacity within one commitment. Difference cumulative
// shares so adjacent queries and the final bucket together account for the entire instalment.
func (l *commitmentLoader) allocateInstalments(
	sc *stackedCommitment,
	starts []time.Time,
	bucket types.WindowSize,
	rangeEnd time.Time,
	instalments []*billingterm.Instalment,
) poolCosts {
	if len(instalments) == 0 || len(starts) == 0 {
		return nil
	}

	anchor := l.sub.BillingAnchor
	endOfTerm := termEnd(l.sub, sc.Commitment)
	costs := make(poolCosts, len(sc.Pools))
	for _, inst := range instalments {
		service := types.Period{Start: maxTime(inst.ServicePeriodStart, sc.StartDate), End: inst.ServicePeriodEnd}
		if endOfTerm != nil {
			service.End = minTime(service.End, *endOfTerm)
		}
		first := truncateToBucketStart(service.Start.UTC(), bucket, &anchor)
		// A projected stack extends past the query. The range holding the bucket end owns its cost.
		end := truncateToBucketStart(minTime(service.End, rangeEnd).UTC(), bucket, &anchor)
		if !starts[0].Before(end) || starts[len(starts)-1].Before(first) {
			continue
		}

		total, _ := periodCapacity(sc.Commitment, sc.Period, service, bucket, anchor)
		if total == 0 {
			continue
		}

		before := types.Period{Start: service.Start, End: maxTime(service.Start, starts[0])}
		count, _ := periodCapacity(sc.Commitment, sc.Period, before, bucket, anchor)
		divisor := decimal.NewFromInt(total)
		previous := inst.Amount.Mul(decimal.NewFromInt(count)).Div(divisor)
		start, _ := slices.BinarySearchFunc(starts, first, time.Time.Compare)
		for w := start; w < len(starts) && starts[w].Before(end); w++ {
			pool := sc.PoolOf[w]
			if pool == noPool {
				continue
			}
			count++
			through := inst.Amount.Mul(decimal.NewFromInt(count)).Div(divisor)
			costs[pool].remaining = sc.Pools[pool]
			costs[pool].cost = costs[pool].cost.Add(through.Sub(previous))
			previous = through
		}
	}
	return costs
}

// Lines draw their share from the same pool. The last draw takes the exact residual.
func (costs poolCosts) take(pool int, units decimal.Decimal) decimal.Decimal {
	if len(costs) == 0 || costs[pool].cost.IsZero() {
		return decimal.Zero
	}
	p := &costs[pool]
	share := p.cost
	if units.LessThan(p.remaining) {
		share = p.cost.Mul(units).Div(p.remaining)
	}
	p.cost = p.cost.Sub(share)
	p.remaining = p.remaining.Sub(units)
	return share
}

// A price change can fall inside a display window. As for commitment terms, the version
// holding the meter bucket's end owns its idle capacity.
func (p *windowPlacer) placeUnused(sc *stackedCommitment, kind types.CommitmentType, used []decimal.Decimal, end time.Time, k int, unused, cost decimal.Decimal) {
	var active []string
	var weights []decimal.Decimal
	for i, line := range sc.Lines {
		item := line.Item
		if !item.StartDate.Before(end) || (!item.EndDate.IsZero() && item.EndDate.Before(end)) {
			continue
		}
		if len(sc.Lines) == 1 {
			p.addCapacity(item.ID, k, kind, unused, unused, cost)
			return
		}

		active = append(active, item.ID)
		weights = append(weights, used[i])
	}

	shares := allocateCostByWeight(unused, weights)
	costs := allocateCostByWeight(cost, shares)
	for i, share := range shares {
		if share.IsPositive() {
			p.addCapacity(active[i], k, kind, share, share, costs[i])
		}
	}
}

func (p *windowPlacer) addCapacity(lineID string, k int, kind types.CommitmentType, committed, unused, cost decimal.Decimal) {
	if !p.starts[k].Before(p.end) {
		return
	}

	capacity := types.WindowCapacity{AllocatedCommitmentCost: cost}
	if unused.IsPositive() {
		capacity.AllocatedIdleCost = cost
	}
	if kind == types.COMMITMENT_TYPE_QUANTITY {
		capacity.CommittedQuantity, capacity.UnusedQuantity = committed, unused
	} else {
		capacity.CommittedAmount, capacity.UnusedAmount = committed, unused
	}

	p.capacityByLine[lineID] = p.capacityByLine[lineID].AddCapacity(capacity)
	if p.grain != "" {
		window := &p.lineWindows(lineID)[k]
		window.WindowCapacity = window.AddCapacity(capacity)
	}
}

// trueUpValue weighs a commitment's true-up by its unused capacity, except that buckets past the range owe what their
// capacity adds to the range's on the committed price, so tiers price the range's capacity first.
func (p *windowPlacer) trueUpValue(l *commitmentLoader, sc *stackedCommitment, keys []time.Time, trueUp decimal.Decimal) []decimal.Decimal {
	unused := p.unused[sc.ID]
	inRange, past := decimal.Zero, decimal.Zero
	for w, pool := range sc.PoolOf {
		switch {
		case pool == noPool:
		case keys[w].Equal(p.end):
			past = past.Add(sc.Pools[pool])
		default:
			inRange = inRange.Add(sc.Pools[pool])
		}
	}

	if !past.IsPositive() {
		return unused
	}

	beyond := accruedAmount(l.scopeByCommitment[sc.ID].amountOf, inRange, inRange.Add(past), sc.Currency)
	return append(allocateCostByWeight(trueUp.Sub(beyond), unused[:len(unused)-1]), beyond)
}

// addWeight adds v to key's weight in display window at.
func addWeight[K comparable](weights map[K][]decimal.Decimal, key K, size, at int, v decimal.Decimal) {
	w := weights[key]
	if w == nil {
		w = make([]decimal.Decimal, size)
		weights[key] = w
	}

	w[at] = w[at].Add(v)
}

// utilized places a commitment's utilized row on a line by the usage it took from the line in each window.
func (p *windowPlacer) utilized(commitmentID, lineID string, amount, quantity decimal.Decimal) {
	p.place(lineID, p.used[commitmentLine{commitmentID: commitmentID, lineID: lineID}], utilizedCharge, amount, quantity)
}

// overage places an overage or plain usage row on its line by the usage the waterfall left in each window it covers, or
// in each window it does not, its amount by what that usage bills there.
func (p *windowPlacer) overage(lineID string, kind types.CommitmentLineKind, amount, quantity decimal.Decimal) {
	units, value := p.covered[lineID], p.coveredValue[lineID]
	if kind == types.CommitmentLinePlain {
		units, value = p.plain[lineID], p.plainValue[lineID]
	}

	p.place(lineID, value, overageCharge, amount, decimal.Zero)
	p.place(lineID, units, overageCharge, decimal.Zero, quantity)
}

// trueUp places a line's share of a commitment's true-up by the capacity the commitment left unused in each window.
func (p *windowPlacer) trueUp(commitmentID, lineID string, amount, quantity decimal.Decimal) {
	p.place(lineID, p.unusedValue[commitmentID], trueUpCharge, amount, decimal.Zero)
	p.place(lineID, p.unused[commitmentID], trueUpCharge, decimal.Zero, quantity)
}

// place shares one row of a line over the display windows by weights: amounts rounded to the currency, quantities not.
func (p *windowPlacer) place(lineID string, weights []decimal.Decimal, charge int, amount, quantity decimal.Decimal) {
	if !p.lines[lineID] || (amount.IsZero() && quantity.IsZero()) {
		return
	}

	if !lo.SomeBy(weights, decimal.Decimal.IsPositive) {
		p.unplaced[lineID] = true
		return
	}

	placed := p.lineWindows(lineID)
	c := billedCharges[charge]
	amounts := roundShares(allocateCostByWeight(amount, weights), p.currency)
	quantities := allocateCostByWeight(quantity, weights)
	for i := range placed {
		*c.amount(&placed[i]) = c.amount(&placed[i]).Add(amounts[i])
		*c.quantity(&placed[i]) = c.quantity(&placed[i]).Add(quantities[i])
	}
}

func (p *windowPlacer) lineWindows(lineID string) []types.CommitmentInfo {
	placed := p.placed[lineID]
	if placed == nil {
		placed = make([]types.CommitmentInfo, len(p.starts))
		p.placed[lineID] = placed
	}

	return placed
}

// windows returns where a line's charges belong, or nil when the line is not placed: a period commitment bills it,
// one of its charges fell in no window, or the request has no window size.
func (p *windowPlacer) windows(lineID string) []billedWindow {
	if p.unplaced[lineID] || p.grain == "" {
		return nil
	}

	var out []billedWindow
	for i, info := range p.placed[lineID] {
		if carriesCharge(&info) && p.starts[i].Before(p.end) {
			out = append(out, billedWindow{start: p.starts[i], billed: info})
		}
	}

	return out
}

// beyond returns what a line's buckets past the range bill. The range does not owe it yet, so it leaves the line's
// total. A line that is not placed keeps it.
func (p *windowPlacer) beyond(lineID string) types.CommitmentInfo {
	last := len(p.starts) - 1
	if last < 0 || p.unplaced[lineID] || p.placed[lineID] == nil || !p.starts[last].Equal(p.end) {
		return types.CommitmentInfo{}
	}

	return p.placed[lineID][last]
}

// placeGroupShares lays each group's period share, split by weights, on the windows the line's charges fell in:
// utilized and overage by the group's own usage there, true-up by the line's unused capacity.
func placeGroupShares(
	groups []*events.DetailedUsageAnalytic,
	shares []types.CommitmentInfo,
	weights []decimal.Decimal,
	placed []billedWindow,
	windows pointWindows,
) {
	holding := make([][]int, len(groups))
	for gi, group := range groups {
		index := newPointIndex(windows, group.Points)
		holding[gi] = make([]int, len(placed))
		for k, bw := range placed {
			holding[gi][k] = index.holding(windows.middleOf(bw.start))
		}
	}

	// natural[gi][k] is the group's part of window k's charges had each window been split on its own.
	aggregation, currency := groups[0].AggregationType, groups[0].Currency
	natural := make([][]types.CommitmentInfo, len(groups))
	for gi := range groups {
		natural[gi] = make([]types.CommitmentInfo, len(placed))
	}

	for k, bw := range placed {
		usage := make([]decimal.Decimal, len(groups))
		for gi, group := range groups {
			if j := holding[gi][k]; j >= 0 {
				usage[gi] = group.Points[j].Billed()
			}
		}

		if lo.EveryBy(usage, decimal.Decimal.IsZero) {
			usage = weights
		}

		for gi, capacity := range splitCapacity(bw.billed.WindowCapacity, usage, weights) {
			natural[gi][k].WindowCapacity = capacity
		}

		for _, c := range billedCharges {
			by := usage
			if c.trueUp {
				by = weights
			}

			amounts := shareBilled(*c.amount(&bw.billed), by, c.trueUp, aggregation)
			quantities := shareBilled(*c.quantity(&bw.billed), by, c.trueUp, aggregation)
			for gi := range groups {
				*c.amount(&natural[gi][k]) = amounts[gi]
				*c.quantity(&natural[gi][k]) = quantities[gi]
			}
		}
	}

	for gi, group := range groups {
		// A charge the group's windows carry none of follows the line's own windows.
		parts := make([]types.CommitmentInfo, len(placed))
		spread := func(field func(*types.CommitmentInfo) *decimal.Decimal, trueUp, round bool) {
			by := lo.Map(natural[gi], func(info types.CommitmentInfo, _ int) decimal.Decimal { return *field(&info) })
			if lo.EveryBy(by, decimal.Decimal.IsZero) {
				by = lo.Map(placed, func(bw billedWindow, _ int) decimal.Decimal { return *field(&bw.billed) })
			}

			values := shareBilled(*field(&shares[gi]), by, trueUp, aggregation)
			if round {
				values = roundShares(values, currency)
			}

			for k := range parts {
				*field(&parts[k]) = values[k]
			}
		}

		for _, c := range billedCharges {
			spread(c.amount, c.trueUp, true)
			spread(c.quantity, c.trueUp, false)
		}

		for k, part := range parts {
			part.WindowCapacity = natural[gi][k].WindowCapacity
			group.CommitmentInfo.WindowCapacity = group.CommitmentInfo.AddCapacity(part.WindowCapacity)
			if !carriesCharge(&part) {
				continue
			}

			j := holding[gi][k]
			if j < 0 {
				start := placed[k].start
				group.Points = append(group.Points, events.UsageAnalyticPoint{Timestamp: start, WindowStart: start})
				j = len(group.Points) - 1
			}

			addToPoint(&group.Points[j], &part)
		}
	}
}

// Split used capacity by usage in this window and idle capacity by period weights.
// The billed shares are rescaled across windows and cannot reconstruct the reserved pool.
func splitCapacity(capacity types.WindowCapacity, usage, weights []decimal.Decimal) []types.WindowCapacity {
	if len(weights) == 1 {
		return []types.WindowCapacity{capacity}
	}
	if capacity.CommittedQuantity.IsZero() && capacity.CommittedAmount.IsZero() {
		return make([]types.WindowCapacity, len(weights))
	}

	usedCost := allocateCostByWeight(capacity.AllocatedCommitmentCost.Sub(capacity.AllocatedIdleCost), usage)
	idleCost := allocateCostByWeight(capacity.AllocatedIdleCost, weights)
	usedUnits := allocateCostByWeight(capacity.CommittedQuantity.Sub(capacity.UnusedQuantity), usage)
	idleUnits := allocateCostByWeight(capacity.UnusedQuantity, weights)
	usedMoney := allocateCostByWeight(capacity.CommittedAmount.Sub(capacity.UnusedAmount), usage)
	idleMoney := allocateCostByWeight(capacity.UnusedAmount, weights)
	shares := make([]types.WindowCapacity, len(weights))
	for i := range shares {
		shares[i] = types.WindowCapacity{
			AllocatedCommitmentCost: usedCost[i].Add(idleCost[i]),
			AllocatedIdleCost:       idleCost[i],
			CommittedQuantity:       usedUnits[i].Add(idleUnits[i]),
			UnusedQuantity:          idleUnits[i],
			CommittedAmount:         usedMoney[i].Add(idleMoney[i]),
			UnusedAmount:            idleMoney[i],
		}
	}
	return shares
}

// shareBilled shares total by weights as splitBilled does: a true-up by positive weights only, usage charges keeping
// signed SUM corrections.
func shareBilled(total decimal.Decimal, weights []decimal.Decimal, trueUp bool, aggregation types.AggregationType) []decimal.Decimal {
	if trueUp {
		return allocateCostByWeight(total, weights)
	}

	return allocateUsageCost(total, weights, aggregation)
}

// addToPoint adds part's charges to point, and their amounts to its cost.
func addToPoint(point *events.UsageAnalyticPoint, part *types.CommitmentInfo) {
	point.ComputedCommitmentUtilizedAmount = point.ComputedCommitmentUtilizedAmount.Add(part.ComputedCommitmentUtilizedAmount)
	point.ComputedOverageAmount = point.ComputedOverageAmount.Add(part.ComputedOverageAmount)
	point.ComputedTrueUpAmount = point.ComputedTrueUpAmount.Add(part.ComputedTrueUpAmount)
	point.ComputedCommitmentUtilizedQuantity = point.ComputedCommitmentUtilizedQuantity.Add(part.ComputedCommitmentUtilizedQuantity)
	point.ComputedOverageQuantity = point.ComputedOverageQuantity.Add(part.ComputedOverageQuantity)
	point.WindowCapacity = point.AddCapacity(part.WindowCapacity)
	point.ComputedTrueUpQuantity = point.ComputedTrueUpQuantity.Add(part.ComputedTrueUpQuantity)
	point.Cost = point.Cost.Add(part.ComputedCommitmentUtilizedAmount).
		Add(part.ComputedOverageAmount).
		Add(part.ComputedTrueUpAmount)
}

// pointIndex finds a group's point by the instants its window holds.
type pointIndex struct {
	windows pointWindows
	points  []events.UsageAnalyticPoint
	order   []int // point indexes by start
}

func newPointIndex(windows pointWindows, points []events.UsageAnalyticPoint) pointIndex {
	order := make([]int, len(points))
	for i := range order {
		order[i] = i
	}

	sort.SliceStable(order, func(a, b int) bool { return points[order[a]].Timestamp.Before(points[order[b]].Timestamp) })
	return pointIndex{windows: windows, points: points, order: order}
}

// holding returns the index of the point whose window holds t, or -1.
func (x pointIndex) holding(t time.Time) int {
	i := sort.Search(len(x.order), func(i int) bool { return x.points[x.order[i]].Timestamp.After(t) }) - 1
	if i < 0 {
		return -1
	}

	j := x.order[i]
	if t.Before(x.windows.endOf(x.points[j].Timestamp)) {
		return j
	}

	return -1
}
