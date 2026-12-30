"""The flake probe runs rarely, so a moved mutation target is caught here."""

import importlib.util
import pathlib
import unittest

ROOT = pathlib.Path(__file__).resolve().parents[2]


class MutantTargetTests(unittest.TestCase):
    def test_every_target_is_unique_in_its_file(self):
        spec = importlib.util.spec_from_file_location("mutants", pathlib.Path(__file__).with_name("flake-diagnostic-mutants.py"))
        module = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(module)
        self.assertTrue(module.PROBES)
        for package, (_, mutants) in module.PROBES.items():
            for name, filename, before, _, _ in mutants:
                with self.subTest(package=package, mutant=name):
                    self.assertEqual((ROOT / filename).read_text(encoding="utf-8").count(before), 1)


if __name__ == "__main__":
    unittest.main()
