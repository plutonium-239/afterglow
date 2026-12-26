"""Build the fixtures for the tokenizer and dense-model parity tests.

Reads message texts from the sample crush.db and writes, for each model
tokenizer, a JSON list of {"text": ..., "ids": [...]} objects, where ids come
from the Hugging Face tokenizers library (the Python reference). It also
writes dense_blink_code.json with the vector that the reference model2vec
StaticModel returns for each text, and sparse_shimmer.json with the document
and query vectors of the reference SparseStaticModel.

Run from the repo root:  uv run python internal/models/testdata/make_fixtures.py
"""

import hashlib
import json
import sqlite3
import sys
from pathlib import Path

from model2vec import StaticModel
from model2vec.sparse import _POOL_EXPONENT, SparseStaticModel
from tokenizers import Tokenizer

ROOT = Path(__file__).resolve().parents[3]
DB_PATH = ROOT / "crush.db"
OUT_DIR = Path(__file__).resolve().parent

HUB = Path.home() / ".cache/huggingface/hub"
BLINK_CODE_DIR = HUB / "models--minishlab--blink-code-16M-int8/snapshots/fab6ed20c9564d7c2b285cabcb977b21544bcd2c"
SHIMMER_DIR = HUB / "models--minishlab--shimmer/snapshots/5340bba846fb05cd1f1b8f027f2659f5fdbf2f06"

TOKENIZERS = [
    (
        "blink_code",
        BLINK_CODE_DIR / "tokenizer.json",
        1,
    ),
    (
        "shimmer",
        HUB / "models--minishlab--shimmer/snapshots/5340bba846fb05cd1f1b8f027f2659f5fdbf2f06/tokenizer.json",
        0,
    ),
]

# (label, maximum texts, minimum length, maximum length); lengths are in characters
BUCKETS = [
    ("very short", 45, 1, 39),
    ("medium", 110, 40, 1999),
    ("long", 40, 2000, 20000),
]

# The number of texts taken from the database for the tokenizer fixtures.
SAMPLED_TEXTS = sum(count for _, count, _, _ in BUCKETS)

# Hand-written questions about code, for the sparse query vectors.
QUERY_EXAMPLES = [
    "how do I fix a nil pointer dereference",
    "read a file line by line in Go",
    "set up authentication with jwt tokens",
    "why is my docker build failing",
    "svelte 5 state management",
    "postgres migration add a not null column",
    "cloudfront signed url access denied",
    "run tests in parallel",
    "retry a failed http request with backoff",
    "split a string by whitespace",
    "find unused exports in typescript",
    "lint error on the pre-commit hook",
    "vite hot reload is not working",
    "return a json error from a hono handler",
    "zod schema for an optional date",
]

EDGE_CASES = [
    "",
    "   \n\t  ",
    "a" * 200,
    "这是一个用中文写的句子，用来测试分词器对中文字符的处理。",
    "cafe\u0301 nai\u0308ve re\u0301sume\u0301",
    "thumbs up: \U0001f44d\U0001f3fd flag: \U0001f1eb\U0001f1ee family: \U0001f468\u200d\U0001f469\u200d\U0001f467\u200d\U0001f466",
    "line one\r\nline two\r\n\tindented\r\n",
    "non\u00a0breaking space between words and a zero\u200dwidth joiner between",
]


def read_texts(db_path):
    """Return the distinct text and thinking texts of all messages, in id order."""
    db = sqlite3.connect(f"file:{db_path}?mode=ro", uri=True)
    texts = []
    seen = set()
    for (parts,) in db.execute("SELECT parts FROM messages ORDER BY id"):
        for part in json.loads(parts):
            data = part.get("data") or {}
            kind = part.get("type")
            if kind == "text":
                text = data.get("text")
            elif kind == "reasoning":
                text = data.get("thinking")
            else:
                continue
            if text and text not in seen:
                seen.add(text)
                texts.append(text)
    db.close()
    return texts


def sample(texts):
    """Pick texts of varied lengths: a fixed number from each length range.

    Texts within a range are ordered by a hash of their content, so the sample
    is varied but the same on every run. Texts with emoji are rare in the
    database, so they are taken first.
    """
    chosen = []
    for _, count, min_len, max_len in BUCKETS:
        bucket = [t for t in texts if min_len <= len(t) <= max_len]
        bucket.sort(key=lambda t: (0 if any(ord(c) > 0x1F000 for c in t) else 1, hashlib.md5(t.encode()).hexdigest()))
        chosen += bucket[:count]
    return chosen


def main():
    """Write the tokenizer fixtures; return the texts they were built from."""
    if not DB_PATH.exists():
        sys.exit(f"sample database not found: {DB_PATH}")
    all_texts = read_texts(DB_PATH)
    texts = sample(all_texts) + EDGE_CASES
    print(f"{len(texts)} texts")

    for name, tokenizer_path, unk_id in TOKENIZERS:
        if not tokenizer_path.exists():
            sys.exit(f"tokenizer.json not found: {tokenizer_path}")
        tokenizer = Tokenizer.from_file(str(tokenizer_path))
        tokenizer.no_truncation()
        fixtures = []
        total_ids = 0
        for text in texts:
            ids = [i for i in tokenizer.encode(text, add_special_tokens=False).ids if i != unk_id]
            fixtures.append({"text": text, "ids": ids})
            total_ids += len(ids)
        out_path = OUT_DIR / f"tokenizer_{name}.json"
        out_path.write_text(json.dumps(fixtures, ensure_ascii=False, indent=1) + "\n", encoding="utf-8")
        print(f"{out_path.name}: {len(fixtures)} texts, {total_ids} ids")
    return all_texts, texts


def write_dense_fixture(all_texts, texts):
    """Write the reference vectors of the blink-code model for each text.

    The longest text in the database is added, because it is longer than the
    model's character limit and exercises the cut that the reference makes
    before tokenizing.
    """
    model_dir = BLINK_CODE_DIR
    if not (model_dir / "model.safetensors").exists():
        sys.exit(f"model files not found: {model_dir}")
    # The model is loaded from the local Hugging Face cache only.
    model = StaticModel.from_pretrained(str(model_dir))
    median_token_length = model.median_token_length
    longest = max(all_texts, key=len)
    print(f"dense fixture adds the longest text in the database: {len(longest)} characters")

    fixture = {
        "max_length": model.max_length,
        "median_token_length": median_token_length,
        "normalize": model.normalize,
        "dim": model.dim,
        "texts": texts + [longest],
    }
    vectors = model.encode(fixture["texts"])
    fixture["vectors"] = [[float(v) for v in vector] for vector in vectors]
    out_path = OUT_DIR / "dense_blink_code.json"
    out_path.write_text(json.dumps(fixture, ensure_ascii=False, indent=1) + "\n", encoding="utf-8")
    print(f"{out_path.name}: {len(fixture['texts'])} texts, dim {fixture['dim']}, max_length {fixture['max_length']}, median token length {median_token_length}")


def write_sparse_fixture(texts):
    """Write the reference document and query vectors of the shimmer model.

    The documents are about 150 of the tokenizer fixture texts, spread over
    short, medium and long ones, plus the edge cases. The queries are
    hand-written questions and the first words of some texts.
    """
    if not (SHIMMER_DIR / "model.safetensors").exists():
        sys.exit(f"model files not found: {SHIMMER_DIR}")
    model = SparseStaticModel.from_pretrained(str(SHIMMER_DIR))
    sampled = texts[:SAMPLED_TEXTS]
    # 150 texts spread evenly over the sampled ones.
    picked = [sampled[i * (len(sampled) - 1) // 149] for i in range(150)]
    documents = picked + texts[SAMPLED_TEXTS:]
    medium = [t for t in sampled if 100 < len(t) < 1500][: 60 : 4]
    queries = QUERY_EXAMPLES + [" ".join(t.split()[:6]) for t in medium] + ["", "   "]

    def terms(matrix_row):
        return [[int(term), float(weight)] for term, weight in zip(matrix_row.indices, matrix_row.data)]

    document_vectors = model.encode_document(documents)
    query_vectors = model.encode_query(queries)
    fixture = {
        "k1": model.k1,
        "norm_coefficient": model.norm_coefficient,
        "length_exponent": model.length_exponent,
        "pool_exponent": _POOL_EXPONENT,
        "max_length": model.max_length,
        "median_token_length": model.median_token_length,
        "dim": model.dim,
        "documents": [
            {"text": text, "terms": terms(document_vectors[i])} for i, text in enumerate(documents)
        ],
        "queries": [{"text": text, "terms": terms(query_vectors[i])} for i, text in enumerate(queries)],
    }
    out_path = OUT_DIR / "sparse_shimmer.json"
    out_path.write_text(json.dumps(fixture, ensure_ascii=False, indent=1) + "\n", encoding="utf-8")
    total_terms = sum(len(d["terms"]) for d in fixture["documents"])
    print(
        f"{out_path.name}: {len(documents)} documents with {total_terms} terms, {len(queries)} queries, "
        f"max_length {fixture['max_length']}, median token length {fixture['median_token_length']}"
    )


if __name__ == "__main__":
    texts = main()
    write_dense_fixture(*texts)
    write_sparse_fixture(texts[1])
