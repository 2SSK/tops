# Workflow `order/42` in `default`

lab (tops-e2e), read 2026-12-29 10:00:10.000Z by tops 0.5.0 through the frontend on vps-01.

## Execution

|  |  |
| --- | --- |
| Run | `0193f0c2-7b1e-7c3a-9d4e-5f6a7b8c9d0e` |
| Type | Order |
| Status | **Completed** |
| Task queue | orders |
| Started | 2026-12-29 10:00:00.000Z |
| Closed | 2026-12-29 10:00:04.000Z (after 4s) |
| History | 14 events, 4 KiB |
| Shard | 212 on vps-02 (10.80.0.12:7234) |

## Pending

Nothing pending: the workflow is closed.

## History

13 events.

| event | count |
| --- | --- |
| WorkflowTaskCompleted | 4 |
| WorkflowTaskScheduled | 4 |
| WorkflowTaskStarted | 4 |
| WorkflowExecutionStarted | 1 |

### Failures

None.

### Last 10 events

| id | time | event |
| --- | --- | --- |
| 4 | 2026-12-29 10:00:00.400Z | WorkflowTaskCompleted |
| 5 | 2026-12-29 10:00:00.500Z | WorkflowTaskScheduled |
| 6 | 2026-12-29 10:00:00.600Z | WorkflowTaskStarted |
| 7 | 2026-12-29 10:00:00.700Z | WorkflowTaskCompleted |
| 8 | 2026-12-29 10:00:00.800Z | WorkflowTaskScheduled |
| 9 | 2026-12-29 10:00:00.900Z | WorkflowTaskStarted |
| 10 | 2026-12-29 10:00:01.000Z | WorkflowTaskCompleted |
| 11 | 2026-12-29 10:00:01.100Z | WorkflowTaskScheduled |
| 12 | 2026-12-29 10:00:01.200Z | WorkflowTaskStarted |
| 13 | 2026-12-29 10:00:01.300Z | WorkflowTaskCompleted |

## Task queues

### orders (Activity)

Backlog 0; 1.2 tasks/s added, 0.0 dispatched.

No worker polled it lately.

## Visibility

|  | execution | visibility |
| --- | --- | --- |
| Status | Completed | Completed |
| Started | 2026-12-29 10:00:00.000Z | 2026-12-29 10:00:00.000Z |
| Closed | 2026-12-29 10:00:04.000Z | 2026-12-29 10:00:04.000Z |

## PostgreSQL sessions

0 sessions of Temporal's role now, through vps-01.

## Logs

0 lines of every role mention the workflow id from 2026-12-29 09:59:00.000Z to 2026-12-29 10:01:04.000Z.
