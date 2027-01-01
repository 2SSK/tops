# Workflow `order/42` in `default`

lab (tops-e2e), read 2026-12-29 10:00:10.000Z by tops 0.5.0 through the frontend on vps-01.

## Execution

|  |  |
| --- | --- |
| Run | `0193f0c2-7b1e-7c3a-9d4e-5f6a7b8c9d0e` |
| Type | Order |
| Status | **Running** |
| Task queue | orders |
| Started | 2026-12-29 10:00:00.000Z |
| Closed | open |
| History | 14 events, 4 KiB |
| Shard | 212 on vps-02 (10.80.0.12:7234) |

## Pending

| activity | type | state | attempt | scheduled | last worker | last failure |
| --- | --- | --- | --- | --- | --- | --- |
| 5 | Charge | Scheduled | 4 of 10 | 2026-12-29 10:00:08.000Z | 4242@worker-1@ | card \| declined retry later |

Child workflows pending: 1.

## History

14 events.

| event | count |
| --- | --- |
| WorkflowTaskCompleted | 4 |
| WorkflowTaskScheduled | 4 |
| WorkflowTaskStarted | 4 |
| WorkflowExecutionStarted | 1 |
| WorkflowTaskFailed | 1 |

### Failures

| id | time | event | failure |
| --- | --- | --- | --- |
| 14 | 2026-12-29 10:00:02.000Z | WorkflowTaskFailed | nondeterminism |

### Last 10 events

| id | time | event |
| --- | --- | --- |
| 5 | 2026-12-29 10:00:00.500Z | WorkflowTaskScheduled |
| 6 | 2026-12-29 10:00:00.600Z | WorkflowTaskStarted |
| 7 | 2026-12-29 10:00:00.700Z | WorkflowTaskCompleted |
| 8 | 2026-12-29 10:00:00.800Z | WorkflowTaskScheduled |
| 9 | 2026-12-29 10:00:00.900Z | WorkflowTaskStarted |
| 10 | 2026-12-29 10:00:01.000Z | WorkflowTaskCompleted |
| 11 | 2026-12-29 10:00:01.100Z | WorkflowTaskScheduled |
| 12 | 2026-12-29 10:00:01.200Z | WorkflowTaskStarted |
| 13 | 2026-12-29 10:00:01.300Z | WorkflowTaskCompleted |
| 14 | 2026-12-29 10:00:02.000Z | WorkflowTaskFailed |

## Task queues

### orders (Workflow)

Backlog 0; 0.5 tasks/s added, 0.5 dispatched.

| poller | last poll |
| --- | --- |
| 4242@worker-1@ | 2026-12-29 10:00:09.000Z |

### orders (Activity)

Backlog 3, the oldest 1m15s; 1.2 tasks/s added, 0.0 dispatched.

No worker polled it lately.

## Visibility

|  | execution | visibility |
| --- | --- | --- |
| Status | Running | Running |
| Started | 2026-12-29 10:00:00.000Z | 2026-12-29 10:00:00.000Z |
| Closed | open | open |

## PostgreSQL sessions

24 sessions of Temporal's role now, through vps-01.

| database | state | waits on | sessions | oldest query |
| --- | --- | --- | --- | --- |
| temporal | active | Lock transactionid | 2 | 1.5s |
| temporal | idle | - | 18 | 3m0s |
| temporal_visibility | idle | Client ClientRead | 4 | - |

## Logs

2 lines of every role mention the workflow id from 2026-12-29 09:59:00.000Z to 2026-12-29 10:00:10.000Z (1 error, 1 info); the last 2:

```
12-29 10:00:02.000  vps-02  history   ERROR  workflow task failed  wf-id=order/42
12-29 10:00:03.000  vps-01  frontend  INFO   describe  wf-id=order/42
```
