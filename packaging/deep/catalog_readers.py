"""Catalog compatibility contract shared with the deploy observer."""

from functools import lru_cache
from pathlib import Path

from bundle_inputs import read_json


@lru_cache(maxsize=1)
def catalog_contract():
    root = Path(__file__).resolve().parents[2]
    return read_json(root / "internal/deployobserve/catalog_readers.json")


def supports_schema(role, version):
    spec = catalog_contract()[role]
    return version in spec.get("extra_versions", ()) or spec["first"] <= version <= spec["last"]
