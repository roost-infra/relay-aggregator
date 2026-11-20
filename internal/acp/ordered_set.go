package acp

// orderedSet mirrors a JavaScript Set<string>: membership plus insertion order.
// Kernel algorithms iterate Sets (effectiveMessageIds, withdrawn ids, …) and
// their results are order-sensitive (error text lists, directMessageIds), so a
// plain Go map would lose parity.
type orderedSet struct {
	order  []string
	values map[string]struct{}
}

func newOrderedSet() *orderedSet {
	return &orderedSet{order: make([]string, 0), values: make(map[string]struct{})}
}

func newOrderedSetFrom(items ...string) *orderedSet {
	set := newOrderedSet()
	for _, item := range items {
		set.Add(item)
	}
	return set
}

func orderedSetFromMap(values map[string]struct{}) *orderedSet {
	set := newOrderedSet()
	for value := range values {
		set.Add(value)
	}
	return set
}

func (set *orderedSet) Add(value string) {
	if _, exists := set.values[value]; exists {
		return
	}
	set.values[value] = struct{}{}
	set.order = append(set.order, value)
}

func (set *orderedSet) Delete(value string) {
	delete(set.values, value)
}

func (set *orderedSet) Has(value string) bool {
	_, exists := set.values[value]
	return exists
}

func (set *orderedSet) Len() int {
	return len(set.values)
}

// Slice returns the live members in insertion order.
func (set *orderedSet) Slice() []string {
	out := make([]string, 0, len(set.values))
	for _, value := range set.order {
		if _, exists := set.values[value]; exists {
			out = append(out, value)
		}
	}
	return out
}

func (set *orderedSet) Clone() *orderedSet {
	clone := newOrderedSet()
	clone.order = append(clone.order, set.order...)
	for value := range set.values {
		clone.values[value] = struct{}{}
	}
	return clone
}

func (set *orderedSet) ToMap() map[string]struct{} {
	out := make(map[string]struct{}, len(set.values))
	for value := range set.values {
		out[value] = struct{}{}
	}
	return out
}
