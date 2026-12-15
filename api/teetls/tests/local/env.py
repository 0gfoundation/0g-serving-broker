import secrets
import sys

for key in ("P1_DB_PASSWORD", "P1_SESSION", "P1_CRYPTO", "P1_ROOT"):
    print(key + "=Test" + secrets.token_hex(14))
print("P1_BIN=" + sys.argv[1])
