package util

import "fmt"

type ValueSequenceCheckerType int

const (
	ValueSeqType_SEQUENCE       ValueSequenceCheckerType = 0
	ValueSeqType_AND            ValueSequenceCheckerType = 1
	ValueSeqType_OR             ValueSequenceCheckerType = 2
	ValueSeqType_EXACT_SEQUENCE ValueSequenceCheckerType = 3
)

type ValueSequenceChecker struct {
	values            []int32       // used for sequences
	valuesHitCountMap map[int32]int //used for OR / AND
	valSeqCheckType   ValueSequenceCheckerType
	currentPos        int
}

func (sc *ValueSequenceChecker) String() string {
	if sc.valSeqCheckType == ValueSeqType_EXACT_SEQUENCE || sc.valSeqCheckType == ValueSeqType_SEQUENCE {
		res := "("
		for i, v := range sc.values {
			if i == sc.currentPos {
				res += "["
			}

			res += fmt.Sprintf("%d", v)

			if i == sc.currentPos {
				res += "]"
			}
			if i != len(sc.values)-1 {
				res += " "
			}
		}
		res += ")"
		return res
	}
	if sc.valSeqCheckType == ValueSeqType_AND {
		return fmt.Sprintf("AND values (%v), still needed (%+v)", sc.values, sc.valuesHitCountMap)
	}
	if sc.valSeqCheckType == ValueSeqType_OR {
		return fmt.Sprintf("OR values (%v)", sc.values)
	}
	return ""
}

func (sc *ValueSequenceChecker) Check(val int32) bool {
	switch sc.valSeqCheckType {
	case ValueSeqType_SEQUENCE:
		if len(sc.values) == 0 {
			return true
		}

		if val == sc.values[sc.currentPos] {
			if sc.advance() {
				// rewind, to be able to reuse the sequence checker
				sc.currentPos = 0
				return true
			}
		}
	case ValueSeqType_EXACT_SEQUENCE:
		if len(sc.values) == 0 {
			return true
		}
		if val == sc.values[sc.currentPos] {
			if sc.advance() {
				// rewind, to be able to reuse the sequence checker
				sc.currentPos = 0
				return true
			}
		} else {
			// Rewind if no out-of-order allowed -- but not all the way to
			// zero blindly. The value that broke the sequence can itself be
			// the start of a new attempt: for (1 2), the input 1 1 2 must
			// match, and resetting to 0 threw away the second 1. What is kept
			// is the longest tail of what was just seen (the matched prefix
			// plus this value) that is also a prefix of the sequence.
			sc.currentPos = sc.restartPos(val)
		}
	case ValueSeqType_AND:
		if remaining, exists := sc.valuesHitCountMap[val]; exists {
			// lower count as we have a hit
			newRemaining := remaining - 1
			sc.valuesHitCountMap[val] = newRemaining

			// if count == 0, remove from map
			if newRemaining < 1 {
				delete(sc.valuesHitCountMap, val)
			}
		}

		// if the map is empty, we succeeded
		if len(sc.valuesHitCountMap) == 0 {
			// ToDo: make this thread save
			// rebuild map to be able to reuse
			valuesHitCountMap := make(map[int32]int)
			for _, val := range sc.values {
				if currentCount, exists := valuesHitCountMap[val]; exists {
					valuesHitCountMap[val] = currentCount + 1
				} else {
					valuesHitCountMap[val] = 1
				}
			}
			sc.valuesHitCountMap = valuesHitCountMap

			return true
		}
	case ValueSeqType_OR:
		if _, exists := sc.valuesHitCountMap[val]; exists {
			return true //every value from the map would produce a hit
		}
	}

	return false
}

// restartPos is where an EXACT_SEQUENCE resumes after val failed to match at
// currentPos. The input so far ended with values[:currentPos] followed by
// val; it returns the length of the longest proper suffix of that which is
// also a prefix of values. Sequences are a handful of values, so the plain
// search is fine.
func (sc *ValueSequenceChecker) restartPos(val int32) int {
	seen := append(append([]int32(nil), sc.values[:sc.currentPos]...), val)
	for start := 1; start < len(seen); start++ {
		tail := seen[start:]
		match := true
		for i, v := range tail {
			if sc.values[i] != v {
				match = false
				break
			}
		}
		if match {
			return len(tail)
		}
	}
	return 0
}

func (sc *ValueSequenceChecker) advance() bool {
	if sc.currentPos++; sc.currentPos >= len(sc.values) {
		return true
	}
	return false
}

func NewValueSequenceChecker(values []int32, valSeqCheckType ValueSequenceCheckerType) *ValueSequenceChecker {
	res := &ValueSequenceChecker{
		values:          values,
		valSeqCheckType: valSeqCheckType,
		currentPos:      0,
	}
	if valSeqCheckType == ValueSeqType_AND || valSeqCheckType == ValueSeqType_OR {
		// convert values to map for easy lookup (and marking for AND)
		res.valuesHitCountMap = make(map[int32]int)
		for _, val := range values {
			if currentCount, exists := res.valuesHitCountMap[val]; exists {
				res.valuesHitCountMap[val] = currentCount + 1
			} else {
				res.valuesHitCountMap[val] = 1
			}
		}
	}
	return res
}
