package hyperion

import (
	"fmt"
	"slices"
	"strings"
)

const (
	defaultDiffContextLines = 2
	maxMyersEditDist        = 2048
)

type diffOpKind uint8

const (
	diffEqual diffOpKind = iota
	diffDelete
	diffInsert
)

type diffOp struct {
	kind    diffOpKind
	text    string
	oldLine int
	newLine int
}

type hunkRange struct {
	startOp int
	endOp   int
}

func buildUnifiedDiff(relPath, beforeText, afterText string, contextLines int) string {
	beforeLines := splitLinesKeepingNewline(strings.ReplaceAll(beforeText, "\r\n", "\n"))
	afterLines := splitLinesKeepingNewline(strings.ReplaceAll(afterText, "\r\n", "\n"))
	ops := computeMyersDiffOps(beforeLines, afterLines)
	hunks := groupDiffHunks(ops, contextLines)

	var diffBuilder strings.Builder
	fmt.Fprintf(&diffBuilder, "--- a/%s\n+++ b/%s\n", relPath, relPath)
	for _, hunk := range hunks {
		formatDiffHunk(&diffBuilder, ops[hunk.startOp:hunk.endOp])
	}
	return diffBuilder.String()
}

func splitLinesKeepingNewline(normalized string) []string {
	if len(normalized) == 0 {
		return nil
	}
	var lines []string
	for cursor := 0; cursor < len(normalized); {
		nlRel := strings.IndexByte(normalized[cursor:], '\n')
		if nlRel < 0 {
			lines = append(lines, normalized[cursor:])
			break
		}
		endPos := cursor + nlRel + 1
		lines = append(lines, normalized[cursor:endPos])
		cursor = endPos
	}
	return lines
}

func computeMyersDiffOps(beforeLines, afterLines []string) []diffOp {
	prefixLen := 0
	for prefixLen < len(beforeLines) && prefixLen < len(afterLines) && beforeLines[prefixLen] == afterLines[prefixLen] {
		prefixLen++
	}
	beforeTail, afterTail := len(beforeLines), len(afterLines)
	for beforeTail > prefixLen && afterTail > prefixLen && beforeLines[beforeTail-1] == afterLines[afterTail-1] {
		beforeTail--
		afterTail--
	}

	middleOps := computeMyersMiddle(beforeLines[prefixLen:beforeTail], afterLines[prefixLen:afterTail])
	ops := make([]diffOp, 0, prefixLen+len(middleOps)+(len(beforeLines)-beforeTail))
	for i := range prefixLen {
		ops = append(ops, diffOp{kind: diffEqual, text: beforeLines[i]})
	}
	ops = append(ops, middleOps...)
	for i := beforeTail; i < len(beforeLines); i++ {
		ops = append(ops, diffOp{kind: diffEqual, text: beforeLines[i]})
	}
	return numberDiffOps(ops)
}

func numberDiffOps(ops []diffOp) []diffOp {
	oldLineNum, newLineNum := 1, 1
	for i := range ops {
		ops[i].oldLine = oldLineNum
		ops[i].newLine = newLineNum
		if ops[i].kind != diffInsert {
			oldLineNum++
		}
		if ops[i].kind != diffDelete {
			newLineNum++
		}
	}
	return ops
}

func computeMyersMiddle(beforeMid, afterMid []string) []diffOp {
	beforeLen, afterLen := len(beforeMid), len(afterMid)
	if beforeLen == 0 && afterLen == 0 {
		return nil
	}
	if beforeLen == 0 || afterLen == 0 {
		return buildLinearReplacementOps(beforeMid, afterMid)
	}

	maxDist := beforeLen + afterLen
	// Bypass quadratic O(D^2) frontier trace retention on large middle replacements so memory stays O(N).
	if maxDist > maxMyersEditDist {
		return buildLinearReplacementOps(beforeMid, afterMid)
	}

	offset := maxDist
	frontier := make([]int, 2*maxDist+1)
	frontier[offset] = advanceMatchingSnake(beforeMid, afterMid, 0, 0)
	if frontier[offset] == beforeLen && frontier[offset] == afterLen {
		return buildEqualOps(beforeMid)
	}

	var trace [][]int
	for dist := 1; dist <= maxDist; dist++ {
		trace = append(trace, slices.Clone(frontier[offset-(dist-1):offset+(dist-1)+1]))
		if stepMyersFrontier(frontier, offset, dist, beforeMid, afterMid) {
			break
		}
	}
	return backtrackMyers(trace, beforeMid, afterMid)
}

func buildLinearReplacementOps(beforeMid, afterMid []string) []diffOp {
	ops := make([]diffOp, 0, len(beforeMid)+len(afterMid))
	for _, line := range beforeMid {
		ops = append(ops, diffOp{kind: diffDelete, text: line})
	}
	for _, line := range afterMid {
		ops = append(ops, diffOp{kind: diffInsert, text: line})
	}
	return ops
}

func stepMyersFrontier(frontier []int, offset, dist int, beforeMid, afterMid []string) bool {
	for diag := -dist; diag <= dist; diag += 2 {
		curX := chooseForwardX(frontier, offset, dist, diag)
		curX = advanceMatchingSnake(beforeMid, afterMid, curX, curX-diag)
		frontier[offset+diag] = curX
		if curX == len(beforeMid) && curX-diag == len(afterMid) {
			return true
		}
	}
	return false
}

func chooseForwardX(frontier []int, offset, dist, diag int) int {
	if diag == -dist || (diag != dist && frontier[offset+diag-1] < frontier[offset+diag+1]) {
		return frontier[offset+diag+1]
	}
	return frontier[offset+diag-1] + 1
}

func advanceMatchingSnake(beforeMid, afterMid []string, startX, startY int) int {
	curX, curY := startX, startY
	for curX < len(beforeMid) && curY < len(afterMid) && beforeMid[curX] == afterMid[curY] {
		curX++
		curY++
	}
	return curX
}

func buildEqualOps(lines []string) []diffOp {
	ops := make([]diffOp, len(lines))
	for i, line := range lines {
		ops[i] = diffOp{kind: diffEqual, text: line}
	}
	return ops
}

func backtrackMyers(trace [][]int, beforeMid, afterMid []string) []diffOp {
	var reversed []diffOp
	curX, curY := len(beforeMid), len(afterMid)
	for dist := len(trace); dist >= 1; dist-- {
		prevWindow := trace[dist-1]
		winOffset := dist - 1
		diag := curX - curY

		prevDiag := diag - 1
		if diag == -dist || (diag != dist && prevWindow[winOffset+diag-1] < prevWindow[winOffset+diag+1]) {
			prevDiag = diag + 1
		}
		prevX := prevWindow[winOffset+prevDiag]
		prevY := prevX - prevDiag

		for curX > prevX && curY > prevY {
			curX--
			curY--
			reversed = append(reversed, diffOp{kind: diffEqual, text: beforeMid[curX]})
		}
		if curX == prevX {
			curY--
			reversed = append(reversed, diffOp{kind: diffInsert, text: afterMid[curY]})
		} else {
			curX--
			reversed = append(reversed, diffOp{kind: diffDelete, text: beforeMid[curX]})
		}
	}
	for curX > 0 {
		curX--
		reversed = append(reversed, diffOp{kind: diffEqual, text: beforeMid[curX]})
	}
	slices.Reverse(reversed)
	return reversed
}

func groupDiffHunks(ops []diffOp, contextLines int) []hunkRange {
	var hunks []hunkRange
	for idx := 0; idx < len(ops); {
		if ops[idx].kind == diffEqual {
			idx++
			continue
		}
		changeStart := idx
		for idx < len(ops) && ops[idx].kind != diffEqual {
			idx++
		}
		startOp := max(0, changeStart-contextLines)
		endOp := min(len(ops), idx+contextLines)
		if len(hunks) > 0 && startOp <= hunks[len(hunks)-1].endOp {
			hunks[len(hunks)-1].endOp = endOp
		} else {
			hunks = append(hunks, hunkRange{startOp: startOp, endOp: endOp})
		}
	}
	return hunks
}

func formatDiffHunk(builder *strings.Builder, hunkOps []diffOp) {
	oldStart, oldCount, newStart, newCount := 0, 0, 0, 0
	for _, op := range hunkOps {
		if op.kind != diffInsert {
			if oldCount == 0 {
				oldStart = op.oldLine
			}
			oldCount++
		}
		if op.kind != diffDelete {
			if newCount == 0 {
				newStart = op.newLine
			}
			newCount++
		}
	}

	fmt.Fprintf(builder, "@@ -%d,%d +%d,%d @@\n", oldStart, oldCount, newStart, newCount)
	for _, op := range hunkOps {
		fmt.Fprintf(builder, "%c%s\n", diffLinePrefix(op.kind), strings.TrimSuffix(op.text, "\n"))
		if !strings.HasSuffix(op.text, "\n") {
			builder.WriteString("\\ No newline at end of file\n")
		}
	}
}

func diffLinePrefix(kind diffOpKind) byte {
	switch kind {
	case diffDelete:
		return '-'
	case diffInsert:
		return '+'
	default:
		return ' '
	}
}
