import { DownloadOutlined, SearchOutlined } from '@ant-design/icons';
import { App, Button, Input, Switch, Table, Tag } from 'antd';
import type { ColumnType, ColumnsType, TablePaginationConfig } from 'antd/es/table';
import type { FilterValue, SorterResult } from 'antd/es/table/interface';
import dayjs from 'dayjs';
import { useEffect, useRef, useState } from 'react';

import { downloadText, toCSV } from '../../../shared/lib';
import { getUserShortTimeFormat } from '../../../shared/time';
import type { AuditLog } from '../model/AuditLog';
import type { GetAuditLogsRequest } from '../model/GetAuditLogsRequest';
import type { GetAuditLogsResponse } from '../model/GetAuditLogsResponse';

const PAGE_SIZE_OPTIONS = [25, 50, 75, 100];
// The API pages at most 1000; an export stops at EXPORT_LIMIT rows.
const EXPORT_PAGE = 1000;
const EXPORT_LIMIT = 50_000;

interface Query {
  page: number;
  pageSize: number;
  user: string;
  action: string;
  sortBy: NonNullable<GetAuditLogsRequest['sortBy']>;
  sortOrder: NonNullable<GetAuditLogsRequest['sortOrder']>;
  mcpOnly: boolean;
}

const initialQuery: Query = {
  page: 1,
  pageSize: PAGE_SIZE_OPTIONS[0],
  user: '',
  action: '',
  sortBy: 'createdAt',
  sortOrder: 'desc',
  mcpOnly: false,
};

// Text search in a column header; filtering, sorting and paging run on the server.
function searchColumn(placeholder: string, value: string): Partial<ColumnType<AuditLog>> {
  return {
    filteredValue: value ? [value] : null,
    filterIcon: (filtered: boolean) => (
      <SearchOutlined className={filtered ? '!text-accent-600' : undefined} />
    ),
    filterDropdown: ({ selectedKeys, setSelectedKeys, confirm, clearFilters }) => (
      <div className="flex w-64 flex-col gap-2 p-2" onKeyDown={(e) => e.stopPropagation()}>
        <Input
          autoFocus
          placeholder={placeholder}
          value={selectedKeys[0] as string | undefined}
          onChange={(e) => setSelectedKeys(e.target.value ? [e.target.value] : [])}
          onPressEnter={() => confirm()}
        />
        <div className="flex justify-end gap-2">
          <Button
            size="small"
            onClick={() => {
              clearFilters?.();
              confirm();
            }}
          >
            Reset
          </Button>
          <Button
            size="small"
            type="primary"
            icon={<SearchOutlined />}
            onClick={() => confirm()}
            className="border-accent-600 bg-accent-600 hover:border-accent-700 hover:bg-accent-700"
          >
            Search
          </Button>
        </div>
      </div>
    ),
  };
}

interface Props {
  title: string;
  /** Fetches one page; called again whenever the page, size, search or sort changes. */
  load: (request: GetAuditLogsRequest) => Promise<GetAuditLogsResponse>;
  /** Changing it (e.g. the project ID) reloads from the first page. */
  scopeKey?: string;
  showProjectColumn?: boolean;
  /** Shows Export CSV, saving the logs matching the search under this file name. */
  exportName?: string;
  /** Offers a switch to show only MCP activity (tool calls, resource reads, writes). */
  showMcpFilter?: boolean;
}

export function AuditLogTable({
  title,
  load,
  scopeKey,
  showProjectColumn = true,
  exportName,
  showMcpFilter = false,
}: Props) {
  const { message } = App.useApp();
  const [auditLogs, setAuditLogs] = useState<AuditLog[]>([]);
  const [total, setTotal] = useState(0);
  // The server stops counting at a cap: total is then "at least".
  const [totalCapped, setTotalCapped] = useState(false);
  const [hasNext, setHasNext] = useState(false);
  // Cursor that reads page N, from page N-1's nextCursor: walking on page by
  // page seeks instead of skipping offset rows. Kept per search and sort.
  const cursors = useRef<{ key: string; byPage: Map<number, string> }>({
    key: '',
    byPage: new Map(),
  });
  const [isLoading, setIsLoading] = useState(true);
  const [query, setQuery] = useState<Query>(initialQuery);
  const requestSeq = useRef(0);
  const [isExporting, setIsExporting] = useState(false);

  const exportCSV = async () => {
    setIsExporting(true);
    try {
      const rows: AuditLog[] = [];
      let cursor: string | undefined;
      for (let offset = 0; offset < EXPORT_LIMIT; offset += EXPORT_PAGE) {
        const page = await load({
          limit: EXPORT_PAGE,
          // By cursor where the server gives one (not when sorted by user).
          offset: cursor ? undefined : offset,
          cursor,
          user: query.user,
          action: query.action,
          sortBy: query.sortBy,
          sortOrder: query.sortOrder,
          category: query.mcpOnly ? 'mcp' : undefined,
        });
        rows.push(...page.auditLogs);
        if (page.auditLogs.length < EXPORT_PAGE) break;
        cursor = page.nextCursor;
      }
      downloadText(
        `${exportName}-${dayjs().format('YYYY-MM-DD')}.csv`,
        toCSV([
          ['Time (UTC)', 'User', 'Email', 'Action', 'Project'],
          ...rows.map((log) => [
            dayjs(log.createdAt).toISOString(),
            log.userName ?? (log.userEmail ? '' : 'System'),
            log.userEmail,
            log.message,
            log.projectName,
          ]),
        ]),
        'text/csv',
      );
      message.success(
        rows.length >= EXPORT_LIMIT
          ? `Exported the first ${EXPORT_LIMIT.toLocaleString()} logs; search to narrow it down`
          : `Exported ${rows.length.toLocaleString()} logs`,
      );
    } catch (error: unknown) {
      message.error(error instanceof Error ? error.message : 'Failed to export audit logs');
    } finally {
      setIsExporting(false);
    }
  };

  useEffect(() => {
    setQuery(initialQuery);
  }, [scopeKey]);

  useEffect(() => {
    // Only the latest request's response is applied.
    const seq = ++requestSeq.current;
    setIsLoading(true);
    const key = [scopeKey, query.pageSize, query.user, query.action, query.sortBy, query.sortOrder]
      .concat(query.mcpOnly ? ['mcp'] : [])
      .join('|');
    if (cursors.current.key !== key) cursors.current = { key, byPage: new Map() };
    const cursor = cursors.current.byPage.get(query.page);
    load({
      limit: query.pageSize,
      offset: cursor ? undefined : (query.page - 1) * query.pageSize,
      cursor,
      user: query.user,
      action: query.action,
      sortBy: query.sortBy,
      sortOrder: query.sortOrder,
      category: query.mcpOnly ? 'mcp' : undefined,
    })
      .then((response) => {
        if (seq !== requestSeq.current) return;
        setAuditLogs(response.auditLogs);
        setTotal(response.total);
        setTotalCapped(!!response.totalCapped);
        setHasNext(!!response.nextCursor);
        if (response.nextCursor) {
          cursors.current.byPage.set(query.page + 1, response.nextCursor);
        }
      })
      .catch((error: unknown) => {
        if (seq !== requestSeq.current) return;
        message.error(error instanceof Error ? error.message : 'Failed to load audit logs');
      })
      .finally(() => {
        if (seq === requestSeq.current) setIsLoading(false);
      });
  }, [query, scopeKey]);

  const handleTableChange = (
    pagination: TablePaginationConfig,
    filters: Record<string, FilterValue | null>,
    sorter: SorterResult<AuditLog> | SorterResult<AuditLog>[],
  ) => {
    const sort = Array.isArray(sorter) ? sorter[0] : sorter;
    const user = (filters.user?.[0] as string | undefined) ?? '';
    const action = (filters.message?.[0] as string | undefined) ?? '';
    const pageSize = pagination.pageSize ?? query.pageSize;
    const filtersChanged =
      user !== query.user || action !== query.action || pageSize !== query.pageSize;

    setQuery({
      ...query,
      // A new search or page size starts again from the first page.
      page: filtersChanged ? 1 : (pagination.current ?? 1),
      pageSize,
      user,
      action,
      sortBy: sort?.order && sort.columnKey === 'user' ? 'user' : 'createdAt',
      // Clearing the sort returns to the default: newest first.
      sortOrder: sort?.order === 'ascend' ? 'asc' : 'desc',
    });
  };

  const sortOrderFor = (key: Query['sortBy']) =>
    query.sortBy === key ? (query.sortOrder === 'asc' ? 'ascend' : 'descend') : null;

  const allColumns: ColumnsType<AuditLog> = [
    {
      title: 'User',
      key: 'user',
      width: 300,
      sorter: true,
      sortOrder: sortOrderFor('user'),
      ...searchColumn('Search name or email', query.user),
      render: (_, record: AuditLog) => {
        if (!record.userEmail && !record.userName) {
          return (
            <span className="inline-block rounded-full bg-gray-100 px-1.5 py-0.5 text-xs font-medium text-gray-600 dark:bg-gray-700 dark:text-gray-300">
              System
            </span>
          );
        }

        const displayText = record.userName
          ? `${record.userName} (${record.userEmail})`
          : record.userEmail;

        return (
          <span className="bg-accent-100 text-accent-800 inline-block rounded-full px-1.5 py-0.5 text-xs font-medium">
            {displayText}
          </span>
        );
      },
    },
    {
      title: 'Action',
      dataIndex: 'message',
      key: 'message',
      ...searchColumn('Search actions', query.action),
      render: (text: string, record: AuditLog) => (
        <span className="text-xs text-gray-900 dark:text-gray-100">
          {record.category === 'mcp' && (
            <Tag color="purple" className="!mr-1 !text-[11px]">
              MCP
            </Tag>
          )}
          {text}
        </span>
      ),
    },
    {
      title: 'Project',
      dataIndex: 'projectName',
      key: 'projectName',
      width: 200,
      render: (projectName: string | undefined) => (
        <span
          className={`inline-block rounded-full px-1.5 py-0.5 text-xs font-medium ${
            projectName
              ? 'bg-blue-100 text-blue-800'
              : 'bg-gray-100 text-gray-600 dark:bg-gray-700 dark:text-gray-300'
          }`}
        >
          {projectName || '-'}
        </span>
      ),
    },
    {
      title: 'Created',
      dataIndex: 'createdAt',
      key: 'createdAt',
      width: 250,
      sorter: true,
      sortOrder: sortOrderFor('createdAt'),
      render: (createdAt: string) => {
        const date = dayjs(createdAt);
        const timeFormat = getUserShortTimeFormat();
        return (
          <span className="text-xs text-gray-700 dark:text-gray-200">
            {`${date.format(timeFormat.format)} (${date.fromNow()})`}
          </span>
        );
      },
    },
  ];

  const columns = showProjectColumn
    ? allColumns
    : allColumns.filter((column) => column.key !== 'projectName');

  const isFiltered = !!(query.user || query.action);
  const totalLabel = totalCapped ? `${total.toLocaleString()}+` : total.toLocaleString();

  return (
    <div className="max-w-[1200px]">
      <div className="mb-4 flex items-center justify-between">
        <h2 className="m-0 text-[15px] font-semibold text-gray-900 dark:text-gray-50">{title}</h2>
        <div className="flex items-center gap-3 text-sm text-gray-500 dark:text-gray-300">
          {showMcpFilter && (
            <label className="flex cursor-pointer items-center gap-1.5">
              <Switch
                size="small"
                checked={query.mcpOnly}
                onChange={(checked) => setQuery({ ...query, page: 1, mcpOnly: checked })}
              />
              <span>Only MCP activity</span>
            </label>
          )}
          <span>
            {totalLabel} {isFiltered ? 'matching' : 'total'} {total === 1 ? 'log' : 'logs'}
          </span>
          {isFiltered && (
            <Button
              size="small"
              type="link"
              className="!px-0"
              onClick={() => setQuery({ ...query, page: 1, user: '', action: '' })}
            >
              Clear search
            </Button>
          )}
          {exportName && (
            <Button
              size="small"
              icon={<DownloadOutlined />}
              loading={isExporting}
              disabled={total === 0}
              onClick={exportCSV}
            >
              Export CSV
            </Button>
          )}
        </div>
      </div>

      <Table<AuditLog>
        columns={columns}
        dataSource={auditLogs}
        rowKey="id"
        size="small"
        className="mb-4"
        loading={isLoading}
        onChange={handleTableChange}
        pagination={{
          current: query.page,
          pageSize: query.pageSize,
          // Past a capped count, one more page stays reachable while there is one.
          total:
            totalCapped && hasNext ? Math.max(total, (query.page + 1) * query.pageSize) : total,
          showSizeChanger: true,
          pageSizeOptions: PAGE_SIZE_OPTIONS,
          showTotal: (_, [from, to]) => `${from}-${to} of ${totalLabel}`,
        }}
      />
    </div>
  );
}
