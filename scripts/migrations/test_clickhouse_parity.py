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
