import tempfile
import unittest
from pathlib import Path

import clickhouse_parity as parity


class MaterializedViewParityTest(unittest.TestCase):
    def load_view(self, cluster="", target="daily", aggregate="sum"):
        sql = (
            f"CREATE MATERIALIZED VIEW IF NOT EXISTS flexprice.mv {cluster}\n"
            f"TO flexprice.{target} AS SELECT {aggregate}(qty) FROM flexprice.usage;"
        )
        with tempfile.TemporaryDirectory() as directory:
            Path(directory, "view.sql").write_text(sql)
            return parity.load(directory, False)["mv"]["view"]

    def test_cluster_clause_is_the_only_deployment_difference(self):
        view = self.load_view()
        self.assertEqual(view, self.load_view("ON CLUSTER '{cluster}'"))
        self.assertNotEqual(view, self.load_view(target="other"))
        self.assertNotEqual(view, self.load_view(aggregate="max"))

    def test_view_preserves_literal_contents(self):
        for value in ("a  b", "a\nb", "a` b", "a-- b", "a; b", "a''  b", r"a\'  b"):
            with self.subTest(value=value):
                definition = self.load_view(aggregate=f"sumIf(qty, name = '{value}') + sum")
                self.assertIn(f"'{value}'", definition)

    def test_repeated_view_is_rejected(self):
        with tempfile.TemporaryDirectory() as directory:
            for aggregate in ("sum", "max"):
                Path(directory, f"{aggregate}.sql").write_text(
                    "CREATE MATERIALIZED VIEW IF NOT EXISTS flexprice.mv "
                    f"TO flexprice.daily AS SELECT {aggregate}(qty) FROM flexprice.usage;"
                )
            with self.assertRaisesRegex(SystemExit, "duplicate materialized view mv"):
                parity.load(directory, False)

    def test_dbmate_markers_and_comments_outside_literals(self):
        sql = """-- migrate:up
            CREATE MATERIALIZED VIEW flexprice.mv -- comment with ' and ;
            TO flexprice.daily AS SELECT 'a;-- migrate:down' FROM flexprice.usage;
            -- migrate:down
            DROP VIEW flexprice.mv;
        """
        with tempfile.TemporaryDirectory() as directory:
            Path(directory, "view.sql").write_text(sql)
            view = parity.load(directory, True)["mv"]["view"]
            self.assertEqual(view, "TO flexprice.daily AS SELECT 'a;-- migrate:down' FROM flexprice.usage")
