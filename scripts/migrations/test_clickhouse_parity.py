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

    def test_quoted_view_and_target_names(self):
        expected = self.load_view()
        with tempfile.TemporaryDirectory() as directory:
            for name, target in (
                ("`flexprice`.mv", "flexprice.daily"),
                ("flexprice.`mv`", "flexprice.daily"),
                ("flexprice.mv", "flexprice.`daily`"),
                ("`flexprice`.`mv`", "`flexprice`.`daily`"),
            ):
                with self.subTest(name=name, target=target):
                    Path(directory, "view.sql").write_text(
                        f"CREATE MATERIALIZED VIEW {name} ON CLUSTER '{{cluster}}' "
                        f"TO {target} AS SELECT sum(qty) FROM flexprice.usage;"
                    )
                    self.assertEqual(parity.load(directory, False)["mv"]["view"], expected)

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

    def test_quoted_identifiers_in_views(self):
        self.assertIn("`sum`(qty)", self.load_view(aggregate="`sum`"))
        for quote in ('"', "`"):
            for name in ("a--x", "a  b", "O'Brien", "a;/*b*/", "a" + quote * 2 + "--b"):
                identifier = quote + name + quote
                with self.subTest(identifier=identifier):
                    view = self.load_view(aggregate=f"sum({identifier}) + sum")
                    self.assertIn(identifier, view)
                    self.assertTrue(view.endswith("FROM flexprice.usage"))

    def test_dbmate_preamble_and_block_comments(self):
        sql = """/* Company's migrations */
            -- migrate:up
            SELECT/* don't split; -- migrate:down */1
            -- migrate:down
            DROP VIEW flexprice.mv;
        """
        self.assertEqual([s.strip() for s in parity.statements(sql, True)], ["SELECT 1"])

    def test_escaped_quotes_do_not_hide_columns(self):
        for default in (r"'a--\'b'", r"'a\'b),c'", "'a''b),c'"):
            with self.subTest(default=default), tempfile.TemporaryDirectory() as directory:
                Path(directory, "table.sql").write_text(
                    f"CREATE TABLE flexprice.t (a String DEFAULT {default}, b String);"
                )
                self.assertEqual(parity.load(directory, False)["t"]["cols"], {"a", "b"})

    def test_dbmate_transaction_option_is_not_sql(self):
        sql = """-- migrate:up transaction:false
CREATE TABLE flexprice.t (a String);
-- migrate:down transaction:false
DROP TABLE flexprice.t;
"""
        with tempfile.TemporaryDirectory() as directory:
            Path(directory, "table.sql").write_text(sql)
            self.assertEqual(parity.load(directory, True)["t"]["cols"], {"a"})

    def test_quoted_null_is_not_a_null_literal(self):
        self.assertNotEqual(
            self.load_view(aggregate="`NULL`, sum"),
            self.load_view(aggregate="NULL, sum"),
        )

    def test_alter_materialized_view_is_rejected(self):
        with tempfile.TemporaryDirectory() as directory:
            Path(directory, "01.sql").write_text(
                "CREATE MATERIALIZED VIEW flexprice.mv "
                "TO flexprice.daily AS SELECT sum(qty) FROM flexprice.usage;"
            )
            Path(directory, "02.sql").write_text(
                "ALTER TABLE flexprice.mv ON CLUSTER '{cluster}' "
                "MODIFY QUERY SELECT max(qty) FROM flexprice.usage;"
            )
            with self.assertRaisesRegex(SystemExit, "unsupported ALTER on materialized view mv"):
                parity.load(directory, False)
