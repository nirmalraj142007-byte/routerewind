# Ranking v2 (Phase 17B): incidents, split and ground truth

Committed alone, on 2026-12-18, before any data of these incidents is
fetched or opened. The machine-readable form is `v2-incidents.json` (same
directory). Nothing here was chosen by looking at RouteViews data: the
choices rest only on the public reports cited below and on the 2018
evidence already in this repository.

## Scope rule

- **Origin hijacks only.** The hijacker's AS is the origin (last AS on the
  path) of the bad announcements. Forged-origin hijacks, where the
  hijacker puts the victim's AS (or another AS) at the end of the path, are
  out of scope: the detector compares origin sets, so it cannot see them.
  Route leaks that keep the victim's origin are out of scope for the same
  reason.
- **IPv4 only**, collector **route-views2**, the same detector
  (`internal/detect/detect.go`, unchanged).
- The detector sees a hijack only as a conflict between a prefix and an
  announced covering prefix whose origin set lacks the hijacker. A hijacked
  prefix that was seen by a selected peer but produced no such conflict is
  **not** excluded: it counts as a miss.

## Exclusion rule

An incident is excluded only if no selected peer saw the hijacked prefix:
no selected peer announced, inside the window, a prefix that matches the
hijack-row rule's prefix and origin conditions (below). Nothing else
excludes an incident, and an excluded incident is reported as excluded,
not dropped.

## Hijack rows

A ranked conflict is a hijack row when its child origin set contains the
hijacker's AS, its ancestor origin set does not, and, when the incident
gives them, its child lies inside the victim range and its start lies
inside the span. The span is the documented start minus 15 min to the
documented end plus 15 min (end = start + 1 h where the reports say "about
an hour"). An incident passes when its best-ranked hijack row is at rank
<= 10 under v2 with the 60 s window.

## Windows and peers

Every window follows the rule the 2018 run used: start at the RIB dump on
the even hour at or before the documented start, minus 2 h; 8 h long. For
2018 this gives 08:00-16:00, the window already in the lock. Peers are
chosen per window by the Day-2 fallback rule (`rrtool day2
-all-full-feed`: all non-noisy full-feed peers of the window's first RIB,
at most 32), the rule that chose `data/peers-2018.json`. Held-out peers
are chosen the same way, in Stage B.

## Selection and split

Four new incidents, chosen for documented origin (the reports name the
hijacker as the origin AS), a documented time, and propagation through
large transit networks (so route-views2 likely saw them). They are put in
two strata by documented size, then split chronologically inside each
stratum, earliest to training:

| Stratum | Training | Held-out |
| --- | --- | --- |
| targeted (<= 100 prefixes) | 2008-02-24 YouTube / AS17557 (+ 2018-04-24 Route 53 / AS10297, already run) | 2017-12-12 DV-LINK / AS39523 |
| mass (thousands of prefixes) | 2020-04-01 Rostelecom / AS12389 | 2021-04-16 Vodafone Idea / AS55410 |

So the held-out set has one incident of each kind, and both are later than
the training incident of their stratum. AS12389 and AS55410 are different
networks; no v2 signal uses an AS number's identity.

## Ground truth

### 2018-route53 (training, already run)

AS10297 announced /24s of Amazon Route 53's 205.251.192.0/21 (AS16509) from
11:05:41 UTC. Rows: child inside 205.251.192.0/21, child origins contain
10297. Committed in `ground-truth.txt` (60d8edf); visibility in
`results/day2-data.md` §7. Window 2018-04-24 08:00-16:00, peers
`data/peers-2018.json`.

### 2008-youtube (training)

Pakistan Telecom (AS17557) announced 208.65.153.0/24, inside YouTube's
208.65.152.0/22 (AS36561), from 18:47 UTC on 2008-02-24; PCCW (AS3491)
propagated it. YouTube announced the /24 itself from 20:07 and two /25s
from 20:18. PCCW withdrew AS17557's prefixes at 21:01; the last
unauthorised announcement RIS received was at 21:01:22 UTC.
Rows: child inside 208.65.152.0/22, child origins contain 17557.
Window 16:00-24:00.
Source: RIPE NCC, "YouTube Hijacking: A RIPE NCC RIS case study" (2008):
https://www.ripe.net/publications/news/youtube-hijacking-a-ripe-ncc-ris-case-study/

### 2020-rostelecom (training)

Rostelecom (AS12389) announced prefixes of Akamai, Cloudflare, Hetzner,
DigitalOcean, Amazon AWS and others for about an hour from 19:28 UTC on
2020-04-01: 8,870 prefixes of almost 200 ASes (Qrator). BGPmon's first
alert was at 19:27:28 UTC. One reported example is a more-specific:
31.13.69.0/24 announced by AS12389 inside Facebook's 31.13.64.0/19
(AS32934). Propagated by Rascom (AS20764), Cogent (AS174) and Level 3
(AS3356).
Rows: child origins contain 12389, ancestor origins do not, start in
[19:12:28, 20:43:00] UTC. Window 16:00-24:00.
Sources: Qrator Labs, "This is how you deal with route leaks" (2020-04-02):
https://habr.com/en/post/495260 ; Security Affairs, quoting BGPmon
(2020-04-06):
https://securityaffairs.com/101134/security/rostelecom-telco-hijacks-internet-traffic.html

### 2017-dvlink (held-out)

DV-LINK-AS (AS39523, Russia), an origin not seen for years, announced 80
prefixes normally announced by Google, Apple, Facebook, Microsoft, Twitch,
NTT Communications and Riot Games, starting at 04:43 UTC on 2017-12-12, in
two episodes of about three minutes each (04:43-04:46 and 07:07-07:10 UTC,
per BGPmon as reported). Propagated via MegaFon (AS31133) and onward mainly
by Hurricane Electric (AS6939).
Rows: child origins contain 39523, ancestor origins do not (no range or
span: the AS was dormant). Window 02:00-10:00.
Sources: Internet Society (MANRS), A. Robachevsky, "Another BGP Routing
Incident Highlights an Internet Without Checkpoints" (2017-12-13):
https://www.internetsociety.org/blog/2017/12/another-bgp-routing-incident-highlights-internet-without-checkpoints/ ;
the episode times and BGPmon's "not seen announcing any prefixes for many
years" as quoted in secondary reports, e.g.
https://kiledjian.com/2017/12/14/was-google-apple-facebook-microsoft.html
and https://securityaffairs.com/66838/hacking/bgp-hijacking-russia.html .
BGPmon's own post now redirects off-site and could not be read.

### 2021-vodafone (held-out)

Vodafone Idea (AS55410) originated over 30,000 prefixes it did not hold
(Google, Microsoft, Akamai, Cloudflare, Fastly and others) from about 13:48
UTC on 2021-04-16, mostly via Airtel (AS9498). Kentik put the event between
13:40 and 14:00 UTC; RIS data shows paths ending "55410 55410 55410".
Rows: child origins contain 55410, ancestor origins do not, start in
[13:25, 14:15] UTC. Window 10:00-18:00.
Sources: A. Siddiqui (MANRS), "A major BGP route leak by AS55410", APNIC
blog (2021-04-26): https://blog.apnic.net/2021/04/26/a-major-bgp-route-leak-by-as55410 ;
A. Bhatia, "Large prefix hijack from Vodafone AS55410" (2021-04):
https://anuragbhatia.com/2021/04/networking/isp-column/large-prefix-hijack-from-vodafone-as55410 ;
Catchpoint calls it an origin hijack:
https://catchpoint.com/blog/vodafone-idea-bgp-leak

## Considered and not chosen

- 2022-08-17 Celer Bridge (AS209243 with AS16509 as origin): forged origin,
  out of scope.
- 2024-06-27 1.1.1.0/24 leak by AS262504: the origin stayed AS13335 (route
  leak), out of scope. The same day's 1.1.1.1/32 by AS267613 is an origin
  hijack, but Cloudflare's report shows it only at other RouteViews
  collectors, not route-views2, and a /32 is filtered widely.
- 2022-03-28 Twitter 104.244.42.0/24 by AS8342: origin hijack, but
  Kentik reports limited propagation (RPKI), and the reports describe an
  exact-prefix announcement.
- 2017-04-26 Rostelecom (AS12389, Visa, Mastercard): the primary report
  (BGPmon) could not be read and the secondary reports disagree on scope
  (50 vs 137 prefixes).

## Ordinary days

Three 24 h days from the pinned window (already fetched and locked), three
different weekdays spread over the window, none of them the Day-2 day
(2026-11-28), chosen before any v2 scan: Tue 2026-11-10, Thu 2026-11-19,
Wed 2026-12-02. Peers: `data/peers.json` (the pinned window's peers).
