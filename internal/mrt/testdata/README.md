# MRT test fixtures

Real RouteViews data, cut from the 2018-04-24 incident window of the
route-views2 collector. Data: University of Oregon RouteViews Project,
licensed CC BY 4.0 (https://creativecommons.org/licenses/by/4.0/). The files
are unmodified prefixes of the decompressed originals.

| File | Source | Content |
| --- | --- | --- |
| `updates-head.mrt` | https://archive.routeviews.org/bgpdata/2018.04/UPDATES/updates.20180424.1100.bz2 | First 300 MRT records (35,780 bytes): 294 BGP4MP MESSAGE_AS4 + 6 BGP4MP MESSAGE; 667 announced and 39 withdrawn prefixes; no state changes |
| `updates-head.mrt.bz2` | same as above | `bzip2 -9` of `updates-head.mrt`, to test `mrt.Open` |
| `rib-head.mrt` | https://archive.routeviews.org/bgpdata/2018.04/RIBS/rib.20180424.1200.bz2 | PEER_INDEX_TABLE + first 82 RIB_IPV4_UNICAST records (203,108 bytes; the 200 KB cap binds before 300 records); 3,636 entries from 46 of the 47 indexed peers |
| `fuzz/FuzzReadUpdates/updates-head-4k` | `updates-head.mrt` | First 4,096 bytes, fuzz seed |
| `fuzz/FuzzReadRIB/rib-head-4k` | `rib-head.mrt` | First 4,096 bytes, fuzz seed |

Cut with:

```
go run ./cmd/rrtool cut -in data/raw/route-views2/2018.04/UPDATES/updates.20180424.1100.bz2 -out internal/mrt/testdata/updates-head.mrt -records 300 -max-bytes 204800
go run ./cmd/rrtool cut -in data/raw/route-views2/2018.04/RIBS/rib.20180424.1200.bz2 -out internal/mrt/testdata/rib-head.mrt -records 301 -max-bytes 204800
```

route-views2 carried no IPv6 in April 2018 (no MP_REACH/MP_UNREACH in the
update files, no RIB_IPV6_UNICAST records), and none of the 32 incident
update files has a BGP4MP state change. IPv6, state changes, AS_SET,
AS4_PATH, BGP4MP_ET and add-path are therefore covered by records crafted in
`reader_test.go`.
