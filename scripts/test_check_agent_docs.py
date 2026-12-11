import importlib.util
import json
import pathlib
import tempfile
import unittest
from unittest import mock

SCRIPT = pathlib.Path(__file__).resolve().parent / "check-agent-docs.py"
SPEC = importlib.util.spec_from_file_location("check_agent_docs", SCRIPT)
check_agent_docs = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(check_agent_docs)

DOCS_URL = check_agent_docs.DOCS_URL
TABLE = "| Topic | Article |\n|---|---|\n| VLANs | `vlans` |\n"


class FixtureTree(unittest.TestCase):
    """A repository root in a temporary directory, for the checks that read it."""

    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = pathlib.Path(tmp.name)
        for patch in (
            mock.patch.object(check_agent_docs, "ROOT", self.root),
            mock.patch.object(
                check_agent_docs, "DOCS_DIR", self.root / "doc" / "content"
            ),
        ):
            patch.start()
            self.addCleanup(patch.stop)

    def write(self, name, text):
        path = self.root / name
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(text, encoding="utf-8")


class ArticleNamesTest(unittest.TestCase):
    def test_table(self):
        text = (
            "| Topic | Article |\n"
            "|---|---|\n"
            "| VLANs | `vlans` |\n"
            "| Files | `mesh`, [reference](references/x.md) |\n"
        )
        self.assertEqual(check_agent_docs.article_names(text), ["vlans", "mesh"])

    def test_articles_header(self):
        text = "| Articles | Topic |\n|---|---|\n| `vlans` | VLANs |\n"
        self.assertEqual(check_agent_docs.article_names(text), ["vlans"])

    def test_empty_cell(self):
        text = "| Topic | Notes | Article |\n|---|---|---|\n| VLANs || `vlans` |\n"
        self.assertEqual(check_agent_docs.article_names(text), ["vlans"])

    def test_escaped_pipe(self):
        text = "| Topic | Article |\n|---|---|\n| a \\| b | `vlans` |\n"
        self.assertEqual(check_agent_docs.article_names(text), ["vlans"])

    def test_code_span_with_pipe(self):
        text = "| Topic | Article |\n|---|---|\n| `a|b` | `vlans` |\n"
        self.assertEqual(check_agent_docs.article_names(text), ["vlans"])

    def test_no_article_column(self):
        text = "| Topic | Page |\n|---|---|\n| VLANs | `vlans` |\n"
        self.assertEqual(check_agent_docs.article_names(text), [])


class CheckSkillLinksTest(FixtureTree):
    def setUp(self):
        super().setUp()
        self.write("doc/content/index.md", "# minimega\n")
        self.write("doc/content/articles/vlans.md", "# VLANs\n")

    def test_no_article_names(self):
        self.write("skills/x/SKILL.md", TABLE.replace("Article", "Page"))
        self.write("skills/x/references/y.md", "No table.\n")
        self.assertEqual(
            check_agent_docs.check_skill_links(),
            ["skills/x/SKILL.md: no table with an Article column names an article"],
        )

    def test_published_urls(self):
        urls = [
            "llms.txt",
            "llms-full.txt",
            "index.md",
            "articles/vlans/index.md",
            "reference/minimega/index.md",
            "articles/vlans/?view=1",
            "articles/vlans/?view=1#top",
            "",
        ]
        text = TABLE + "".join(f"See {DOCS_URL}{url}.\n" for url in urls)
        self.write("skills/x/SKILL.md", text)
        self.assertEqual(check_agent_docs.check_skill_links(), [])

    def test_bad_url(self):
        self.write("skills/x/SKILL.md", TABLE + f"See {DOCS_URL}articles/nope/.\n")
        self.assertEqual(
            check_agent_docs.check_skill_links(),
            [
                f"skills/x/SKILL.md: {DOCS_URL}articles/nope/: "
                "doc/content/ has no page for this URL"
            ],
        )

    def test_missing_article(self):
        self.write("skills/x/SKILL.md", TABLE.replace("vlans", "nope"))
        self.assertEqual(
            check_agent_docs.check_skill_links(),
            [
                "skills/x/SKILL.md: article `nope`: "
                "doc/content/articles/nope.md does not exist"
            ],
        )


class CheckPluginSkillsTest(FixtureTree):
    def setUp(self):
        super().setUp()
        self.write("skills/x/SKILL.md", TABLE)

    def test_listed(self):
        manifest = {"plugins": [{"source": "skills", "skills": ["x"]}]}
        self.write(".claude-plugin/marketplace.json", json.dumps(manifest))
        self.assertEqual(check_agent_docs.check_plugin_skills(), [])

    def test_bad_manifest(self):
        for manifest in ("{", "{}", '{"plugins": [{"skills": 5}]}'):
            with self.subTest(manifest=manifest):
                self.write(".claude-plugin/marketplace.json", manifest)
                problems = check_agent_docs.check_plugin_skills()
                self.assertEqual(len(problems), 1)
                self.assertTrue(
                    problems[0].startswith(
                        ".claude-plugin/marketplace.json: cannot read the `skills` list"
                    ),
                    problems[0],
                )

    def test_unlisted_and_missing(self):
        manifest = {"plugins": [{"source": "skills", "skills": ["gone"]}]}
        self.write(".claude-plugin/marketplace.json", json.dumps(manifest))
        self.assertEqual(
            check_agent_docs.check_plugin_skills(),
            [
                ".claude-plugin/marketplace.json: the skill skills/x "
                "is not in a `skills` list",
                ".claude-plugin/marketplace.json: skills/gone is in a `skills` list, "
                "and has no SKILL.md",
            ],
        )


if __name__ == "__main__":
    unittest.main()
