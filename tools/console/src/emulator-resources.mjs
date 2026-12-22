// Lists that the AWS Emulator keeps for the services an operator delegated.
// The server names those services and reads the lists. This module holds only
// how each list looks and where the console shows it.
const list = (service, title, ...columns) => Object.freeze({service, title, columns: Object.freeze(columns)});

const views = new Map([
  ['cfn', list('cloudformation', ['Stacks', 'スタック'], 'name', 'status', 'created', 'modified', 'description')],
  ['lambda', list('lambda', ['Functions', '関数'], 'name', 'runtime', 'memory', 'timeout', 'modified', 'description')],
  ['dynamodb', list('dynamodb', ['Tables', 'テーブル'], 'name', 'status', 'billing', 'items', 'created')],
  ['cognito-idp', list('cognito-idp', ['User pools', 'ユーザープール'], 'name', 'id', 'created', 'modified')],
  ['s3', list('s3', ['Buckets', 'バケット'], 'name', 'region', 'created')],
  ['iam', list('iam', ['Roles', 'ロール'], 'name', 'path', 'created', 'description')],
  ['logs', list('logs', ['Log groups', 'ロググループ'], 'name', 'retention', 'bytes', 'created')],
]);
const catalogViews = new Map([
  ['codebuild', list('codebuild', ['Build projects', 'ビルドプロジェクト'], 'name', 'source', 'image', 'modified', 'description')],
  ['stepfunctions', list('states', ['State machines', 'ステートマシン'], 'name', 'type', 'created', 'arn')],
]);

export const EMULATOR_COLUMNS = Object.freeze({
  name: ['Name', '名前'], status: ['Status', '状態'], created: ['Created', '作成日時'], modified: ['Last modified', '最終更新日時'],
  description: ['Description', '説明'], runtime: ['Runtime', 'ランタイム'], memory: ['Memory', 'メモリ'], timeout: ['Timeout', 'タイムアウト'],
  billing: ['Capacity mode', 'キャパシティーモード'], items: ['Items', '項目数'], id: ['ID', 'ID'], region: ['Region', 'リージョン'],
  path: ['Path', 'パス'], retention: ['Retention', '保持期間'], bytes: ['Stored bytes', '保存バイト数'], source: ['Source', 'ソース'],
  image: ['Image', 'イメージ'], type: ['Type', 'タイプ'], arn: ['ARN', 'ARN'],
});

// A page that shows a delegated service gets that service's list. "part" keeps
// the page of the simulator below the list. catalogModel is the service that
// is selected in the service catalog.
export function emulatorList(capabilities, principal, service, catalogModel) {
  if (principal !== 'simulator-admin' || !capabilities || capabilities.consoleScope) return null;
  const view = service === 'catalog' ? catalogViews.get(catalogModel) : views.get(service);
  const extent = view && capabilities.emulatorResources?.[view.service];
  return extent === 'all' || extent === 'part' ? {...view, partial: extent === 'part'} : null;
}

export async function readEmulatorResources(request, service, region, signal) {
  const response = await request('/_simulator/v1/emulator-resources/' + service + '?' + new URLSearchParams({region}), {signal});
  const answer = await response.json();
  if (answer?.Service !== service || answer.Region !== region || !Array.isArray(answer.Items)
      || typeof answer.Truncated !== 'boolean' || !answer.Items.every(item => typeof item?.name === 'string')) {
    throw Error('Invalid list of AWS Emulator resources.');
  }
  return {items: answer.Items, truncated: answer.Truncated};
}

export function statusKind(status) {
  if (/FAILED|ROLLBACK/.test(status)) return 'error';
  if (/_IN_PROGRESS$|^(CREATING|UPDATING|DELETING)$/.test(status)) return 'in-progress';
  return /COMPLETE$|^ACTIVE$/.test(status) ? 'success' : 'info';
}

// resourceText formats one attribute. locale is a BCP 47 tag.
export function resourceText(column, value, locale) {
  const japanese = locale.startsWith('ja');
  // CloudWatch Logs omits the retention of a group that never expires.
  if (column === 'retention') return value ? value + (japanese ? '日' : ' days') : japanese ? '失効しない' : 'Never expire';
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

export function compareResources(column, left, right) {
  const a = left[column] ?? '', b = right[column] ?? '';
  return typeof a === 'number' && typeof b === 'number' ? a - b : String(a).localeCompare(String(b));
}
