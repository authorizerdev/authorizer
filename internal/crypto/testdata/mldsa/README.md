Test-only ML-DSA keys, generated with OpenSSL 4.1 to check interoperability
with an implementation other than Go's. Never use them anywhere else.

    openssl genpkey -algorithm ML-DSA-65 -provparam ml-dsa.output_formats=seed-only -out mldsa65-private.pem
    openssl pkey -in mldsa65-private.pem -pubout -out mldsa65-public.pem
    # OpenSSL's default form (seed and expanded key), which Go refuses:
    openssl genpkey -algorithm ML-DSA-65 -out mldsa65-private-seed-and-expanded.pem

openssl-signed.jwt is a JWS whose signature was made by
`openssl pkeyutl -sign -rawin -inkey mldsa65-private.pem` over the JWS signing
input (header `{"alg":"ML-DSA-65","typ":"JWT"}`).
