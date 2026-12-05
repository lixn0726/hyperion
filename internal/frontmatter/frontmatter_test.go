package frontmatter

import "testing"

func TestParseSkill(t *testing.T) {
	t.Run("plain markdown without frontmatter strips BOM only", func(t *testing.T) {
		name, desc, body := ParseSkill("\ufeff# Title\nBody text.")
		if name != "" || desc != "" || body != "# Title\nBody text." {
			t.Fatalf("got (%q, %q, %q)", name, desc, body)
		}
	})

	t.Run("unclosed frontmatter falls back to full content", func(t *testing.T) {
		raw := "---\nname: broken\n# never closed"
		name, desc, body := ParseSkill(raw)
		if name != "" || desc != "" || body != raw {
			t.Fatalf("got (%q, %q, %q)", name, desc, body)
		}
	})

	t.Run("BOM CRLF double-quoted scalar and inline comment with dots fence", func(t *testing.T) {
		raw := "\ufeff---\r\nname: deploy-guide # trailing comment\r\ndescription: \"How to deploy: safely\"\r\nmetadata:\r\n  name: nested-ignored\r\n...\r\nRun tests first.\r\n"
		name, desc, body := ParseSkill(raw)
		if name != "deploy-guide" || desc != "How to deploy: safely" || body != "Run tests first.\n" {
			t.Fatalf("got (%q, %q, %q)", name, desc, body)
		}
	})

	t.Run("single quoted escaped quote", func(t *testing.T) {
		raw := "---\nname: linked\ndescription: 'Single quoted with ''escaped'' quote'\n---\nBody."
		name, desc, body := ParseSkill(raw)
		if name != "linked" || desc != "Single quoted with 'escaped' quote" || body != "Body." {
			t.Fatalf("got (%q, %q, %q)", name, desc, body)
		}
	})

	t.Run("folded and literal block scalars", func(t *testing.T) {
		foldedRaw := "---\nname: folded\ndescription: >-\n  Line one\n  line two\n\n  paragraph two\n---\nBody"
		name, desc, body := ParseSkill(foldedRaw)
		if name != "folded" || desc != "Line one line two\nparagraph two" || body != "Body" {
			t.Fatalf("folded got (%q, %q, %q)", name, desc, body)
		}

		literalRaw := "---\nname: lit\ndescription: |\n  Literal line one\n  Literal line two\n---\nBody"
		name, desc, body = ParseSkill(literalRaw)
		if name != "lit" || desc != "Literal line one\nLiteral line two" || body != "Body" {
			t.Fatalf("literal got (%q, %q, %q)", name, desc, body)
		}
	})
}
