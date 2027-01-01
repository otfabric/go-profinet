# Limits

What go-profinet bounds, so that a peer, a file or a slow callback cannot
make it keep or compute without end: the value, what happens beyond it and
the test that reaches it. "Configurable" names the option; everything else
is a constant. Limits of the protocol itself (a C_SDU of 1440 octets, a name
of 240) are listed where the library enforces them.

An error beyond a limit matches `profinet.ErrResourceExhausted` unless the
row says otherwise ([ERRORS.md](ERRORS.md)).

## From the network

| Limit | Value | Configurable | Beyond it | Test |
|---|---|---|---|---|
| DCP data of a frame | 1488 octets (`dcp.MaxDataLen`) | no | not sent: `ErrInvalidConfig`; received: malformed, counted | `dcp/dcp_more_test.go`, `hostile_test.go` |
| DCP Identify responses waiting for their delay | 16 | `ResponderOptions.MaxPendingIdentify` | the request is not answered | `dcp` `dcp_more_test.go` |
| Stations one Identify collects | 4096 | `IdentifyOptions.Max` | the stations so far, with the error | `dcp` `TestIdentifyBound` |
| Source addresses of a DCP rate limit | 64, at most 1024 | `Policy…Sources` | further sources share one bucket | `dcp/policy_test.go` |
| Blocks of a DCP Set | 186, what one answer holds | no | ignored and counted; nothing is changed | `dcp` `TestSetBlocksBound` |
| A DCP Set | 2 s | `Policy.SetTimeout` | the call is abandoned, the Set is answered "SET not possible" | `dcp/setdeadline_test.go` |
| DHCP options of a device | what an Identify response holds beside a name of 240 octets | no | the Set is answered "resource error"; configured: `ErrInvalidConfig` | `device` `TestDHCPOptionsFitIdentify` |
| Refusals reported at a time (`Allowlist.Refused`) | 16 | no | not called; a warning is logged | `dcp/allow_bound_test.go`, `controller/refused_context_test.go` |
| RPC message | 64 KiB, 256 fragments | `MaxMessage` | client: the call fails; server: rejected | `rpc/rpc_more_test.go` |
| RPC activities a server knows | 64 | `ServerOptions.MaxActivities` | an idle one, of the source that has most (an IPv4 address or an IPv6 /64, whose hosts count as one), gives way, which forged addresses defeat; with none idle the call is rejected (server too busy) | `rpc` `TestEvictionIsPerPeer`, `activity_limit_test.go` |
| RPC handlers at a time | 8; a device lets 6 run application code, one per source | `ServerOptions.Workers` | waits, at most `HandlerTimeout` (30 s), then server too busy | `rpc/server_guard_test.go`, `device` `TestApplicationBudget` |
| RPC answers of the receiver being sent | 32, of which 8 to one source (an IPv4 address or an IPv6 /64) | no | not sent; the peer repeats its request. Forged addresses can take all 32 | `rpc/reply_test.go` |
| A factory reset that waits for a change being saved | the rest of the Set's deadline (`Policy.SetTimeout`, 2 s) | `Policy.SetTimeout` | the Set is answered "SET not possible", as any that exceeds its deadline; the application has reset its data | `device` `TestResetWaitsForTheStore` |
| ARs of a device | `Capabilities.MaxARs`, 2 when zero | the model | Connect refused, out of AR resources | `device/connect_test.go` |
| A Connect that waits for ARs that are ending | 1 s | no | refused, out of AR resources or state conflict | `device/reconnect_test.go` |
| Alarms received and not yet handled, per alarm endpoint | 32 | no | not acknowledged; the peer repeats | `alarm` `TestSlowApplication` |
| Diagnosis alarms owed after a failed send, per submodule | 64 | no | the oldest gives way | `device/diagcover_test.go` |
| Nesting of MultipleBlockHeader in PDRealData | 4 | no | `ErrMalformed` | `pnio/pdreal_limits_test.go` |
| LLDP neighbors of an agent | 16 | `AgentOptions.MaxNeighbors` | the one heard from longest ago gives way | `lldp` `TestFullTableTakesTheRealNeighbor` |
| ARP table | 1024 addresses | no | an address is learned only from traffic for the stack itself, in place of the one used longest ago | `netstack/bounds_test.go` |
| Datagrams a socket of `netstack` holds | 64 | `Config.QueueLen` | dropped | `netstack` `TestReceiveFiltering` |
| Stations a bridge learns | 1024 | `Config.MaxFDB` | not learned: their frames are flooded | `l2/bridge` `TestDefaultMaxFDB` |
| Wait for room in the send buffer of an AF_PACKET socket | 100 ms, or the context if shorter | no | `ErrTimeout`; the frame is not sent (an alarm: `ErrResourceExhausted`) | `l2/afpacket/write_wait_test.go` (real Layer 2) |
| SNMP response | 1472 octets, 484 to 65 507 | `Config.MaxMessageSize` | GetBulk is cut; another request is answered tooBig | `snmp` `TestDefaultMaxMessageSize` |
| SNMP request | 512 variable bindings, an OID of 128 sub-identifiers, a length of 4 octets | no | `ErrMalformed`, dropped and counted | `snmp/codec_test.go`, `TestLengthOctetsBound` |
| SNMP GetBulk | 32 repetitions, 256 variable bindings | `MaxRepetitions`, `MaxBulkVarBinds` | cut | `snmp/agent_test.go` |
| SNMP requests | 1000 a second, bursts of 200 | `Config.Rate`, `Config.Burst` | dropped and counted | `snmp/agent_test.go` |
| LLDP-MIB port number | 1 to 4096 (LldpPortNumber) | no | no row | `snmp` `TestPortNumberBound` |

## From files and configuration

| Limit | Value | Configurable | Beyond it | Test |
|---|---|---|---|---|
| GSDML document | 64 MiB, 1 048 576 elements | no | refused | `gsdml/bounds_test.go`, `gsdml/typed/node_test.go` |
| Nesting of a typed document | 256 (`typed.MaxDepth`) | no | refused | `gsdml/typed/node_test.go` |
| Namespace name, digits of a number (`gsdml/typed`) | 512 octets, 4096 digits | no | refused by `ParseNode` and `Decode` | `gsdml/typed/limits_test.go` |
| Issues of a schema validation | 1000 | no | `SchemaError.Truncated` | `gsdml/typed` `TestMaxIssues` |
| Issues of `Check` (of each severity), of a plan and of a package | 16 384 | no | one issue (`limit`) counts or names the rest | `gsdml/bounds_test.go`, `gsdml/limits_test.go`, `gsdml/gsdx/bounds_test.go` |
| Issues of one parameter record | 1024 | no | the rest is not listed | `gsdml/parameters_check_test.go` |
| ValueItem values one `Check` works through, one more for every 64 octets of a long one | 2 097 152, and 262 144 held | no | issues of severity unvalidated name the fields not compared; held sets are read again | `gsdml/limits_test.go` |
| AllowedValues | 4096 values, 128 digits, an exponent of 400 | no | `ErrUnsupported` | `gsdml/parameters_test.go`, `TestAllowedExponent` |
| Record of a model | 65 535 octets | no | `ErrMalformed` | `gsdml/model_limits_test.go` |
| Parameter records of a model | 16 MiB, 65 536 plugged records | no | the octets refused by `gsdml`; `ErrInvalidConfig` from `model.Validate`, `Resolve` and `PlanParameters` for the records | `gsdml/model_limits_test.go`, `model/bounds_test.go`, `gsdml` `TestResolvePluggedRecords`, `TestPlanPluggedRecords` |
| Parameter records of all device access points in one `AnalyzeModels` | 64 MiB, a record counting 64 octets beside its data | no | the report of the access point has the error | `gsdml` `TestAnalyzeModelsLimit` |
| Submodules of a module, and plugged in a device | 1440 | no | `ErrMalformed` from `ToModel`, else `ErrInvalidConfig` | `gsdml/bounds_test.go`, `model/bounds_test.go` |
| Input and output C_SDU | 1440 octets each | no | `ErrInvalidConfig` | `model` `TestValidateCSDU` |
| Subslots expanded for a configuration | 262 144, 65 536 of them defaults | no | refused | `gsdml` `TestSubslotExpansionBounded`, `config_test.go` |
| GSDX package | 4096 parts, 64 MiB a part, 256 MiB in all, ratio 200 for a part above 64 KiB | `gsdx.Options` | refused | `gsdml/gsdx` `TestDefaultPackageLimits`, `TestLimits` |
| XML elements of the package model of a GSDX package | 65 536, or 16 for each entry of a larger `MaxParts` | `gsdx.Options.MaxParts` | refused | `gsdml/gsdx/bounds_test.go` |
| Texts of a GSDX issue, resolved relationship targets | 512 octets, 16 MiB in all | no | cut; refused | `gsdml/gsdx/text_limits_test.go` |
| Value and key of a `store.Dir` | 1 MiB, 64 octets | `DirOptions.MaxValueSize` | refused; the stored value stays | `store` `TestDefaultMaxValueSize`, `store_test.go` |

## The application's own callbacks

| Limit | Value | Beyond it | Test |
|---|---|---|---|
| Observations waiting (metrics, `Events`, `Audit`, `Refused`, notifications) | 256 a queue | dropped and counted | `internal/guard/queue_test.go` |
| `OnInput`, `OnOutput`, `OnChange` | 1 waiting call | calls that arrive meanwhile are one call | `controller`, `device`, `lldp`, `mrp` tests |
| Abandoned `PrmEnd` and `AlarmAck` calls of a device | `MaxARs`, 2 × `MaxARs` | the AR is aborted; the acknowledgement is not reported | `device/callbackrows_test.go` |

What one application configures is not bounded: the devices of a controller,
the subscriptions of a mux with their queue lengths, the size of a MIB.
