package openaianthropic

import crand "crypto/rand"

func crandRead(b []byte) (int, error) { return crand.Read(b) }
