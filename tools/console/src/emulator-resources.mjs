// Lists that the AWS Emulator keeps for the services an operator delegated.
// The server names those services and reads the lists. This module holds only
// how each list looks and where the console shows it. A list belongs to one
// Region unless it has a wider extent. The console follows a list whose
// resources an operator watches, and opens each of them.
const list = (service, title, ...columns) => Object.freeze({service, title, columns: Object.freeze(columns)});
const wide = (extent, view) => Object.freeze({...view, extent});
const named = (label, view) => Object.freeze({...view, label});

const views = new Map([
  ['cfn', Object.freeze({...list('cloudformation', ['Stacks', 'スタック'], 'name', 'status', 'created', 'modified', 'description'), follow: true})],
  ['lambda', list('lambda', ['Functions', '関数'], 'name', 'package', 'runtime', 'memory', 'timeout', 'modified', 'description')],
  ['dynamodb', list('dynamodb', ['Tables', 'テーブル'], 'name', 'status', 'billing', 'items', 'created')],
  ['cognito-idp', list('cognito-idp', ['User pools', 'ユーザープール'], 'name', 'id', 'created', 'modified')],
  ['s3', wide('all', list('s3', ['Buckets', 'バケット'], 'name', 'region', 'created'))],
  ['iam', wide('global', list('iam', ['Roles', 'ロール'], 'name', 'path', 'created', 'description'))],
  ['logs', list('logs', ['Log groups', 'ロググループ'], 'name', 'retention', 'bytes', 'created')],
]);
const catalogViews = new Map([
  ['codebuild', named('CodeBuild', list('codebuild', ['Build projects', 'ビルドプロジェクト'], 'name', 'source', 'image', 'modified', 'description'))],
  ['stepfunctions', named('Step Functions', list('states', ['State machines', 'ステートマシン'], 'name', 'type', 'created', 'arn'))],
]);

export const EMULATOR_COLUMNS = Object.freeze({
  name: ['Name', '名前'], status: ['Status', '状態'], created: ['Created', '作成日時'], modified: ['Last modified', '最終更新日時'],
  description: ['Description', '説明'], package: ['Package type', 'パッケージの種類'], runtime: ['Runtime', 'ランタイム'], memory: ['Memory', 'メモリ'], timeout: ['Timeout', 'タイムアウト'],
  billing: ['Capacity mode', 'キャパシティーモード'], items: ['Items', '項目数'], id: ['ID', 'ID'], region: ['Region', 'リージョン'],
  path: ['Path', 'パス'], retention: ['Retention', '保持期間'], bytes: ['Stored bytes', '保存バイト数'], source: ['Source', 'ソース'],
  image: ['Image', 'イメージ'], type: ['Type', 'タイプ'], arn: ['ARN', 'ARN'],
});

// Only the operator sees the lists. An operator who tries out an exercise
// identity, or who works in the scope of a session, does not.
export function capabilitiesForOperator(capabilities, principal) {
  if (!capabilities?.emulatorResources || principal === 'simulator-admin' && !capabilities.consoleScope) return capabilities;
  const {emulatorResources, ...rest} = capabilities;
  return rest;
}

// A page that shows a delegated service gets that service's list. "part" keeps
// the page of the simulator below the list. catalogModel is the service that
// is selected in the service catalog.
export function emulatorList(capabilities, service, catalogModel) {
  const view = service === 'catalog' ? catalogViews.get(catalogModel) : views.get(service);
  const share = view && capabilities?.emulatorResources?.[view.service];
  return share === 'all' || share === 'part' ? {...view, partial: share === 'part'} : null;
}

// The service menu describes a delegated service by its list, because the
// actions of the simulator's own page are not there.
export function emulatorHint(capabilities, service) {
  const view = emulatorList(capabilities, service);
  return view && [view.title[0] + ' in the AWS Emulator (read-only)', 'AWS Emulator の' + view.title[1] + '（読み取り専用）'];
}

export class InvalidList extends Error {}

export async function readEmulatorResources(request, service, region, signal) {
  const response = await request('/_simulator/v1/emulator-resources/' + service + '?' + new URLSearchParams({region}), {signal});
  // A body that is not JSON is an invalid list too. A cancel keeps its own error.
  const answer = await response.json().catch(failure => { throw failure instanceof SyntaxError ? new InvalidList() : failure; });
  if (answer?.Service !== service || answer.Region !== region || !Array.isArray(answer.Items)
      || typeof answer.Truncated !== 'boolean' || !answer.Items.every(item => typeof item?.name === 'string' && item.name)) {
    throw new InvalidList();
  }
  return {items: answer.Items, truncated: answer.Truncated};
}

export function statusKind(status) {
  if (status === 'INCOMPLETE') return 'pending';
  if (/FAILED|ROLLBACK/.test(status)) return 'error';
  if (/_IN_PROGRESS$|^(CREATING|UPDATING|DELETING)$/.test(status)) return 'in-progress';
  return /COMPLETE$|^ACTIVE$/.test(status) ? 'success' : 'info';
}

// resourceText formats one attribute. locale is a BCP 47 tag.
export function resourceText(column, value, locale) {
  const japanese = locale.startsWith('ja');
  // CloudWatch Logs omits the retention of a group that never expires.
  if (column === 'retention') return value ? value + (japanese ? '日' : value === 1 ? ' day' : ' days') : japanese ? '失効しない' : 'Never expire';
  if (value === undefined || value === null || value === '') return '—';
  switch (column) {
    case 'created': case 'modified': {
      const at = new Date(value);
      return Number.isNaN(at.getTime()) ? String(value) : at.toLocaleString(locale);
    }
    case 'memory': return value + ' MB';
    case 'timeout': return value + (japanese ? '秒' : ' s');
    case 'items': case 'bytes': return Number(value).toLocaleString(locale);
    default: return String(value);
  }
}

// matchesResource searches what the table shows and the value behind it.
export function matchesResource(view, item, words, locale) {
  return view.columns.some(column => [String(item[column] ?? ''), resourceText(column, item[column], locale)]
    .some(text => text.toLowerCase().includes(words)));
}

// compareResources puts missing values first, then text, then numbers and
// times. A time counts as an instant, whatever its offset.
export function compareResources(column, left, right) {
  const [a, b] = [left, right].map(item => {
    const value = item[column] ?? '';
    const number = column === 'created' || column === 'modified' ? Date.parse(value) : typeof value === 'number' ? value : NaN;
    return Number.isNaN(number) ? [0, String(value)] : [1, number];
  });
  return a[0] - b[0] || (a[0] === 0 ? a[1].localeCompare(b[1]) : a[1] - b[1]);
}
