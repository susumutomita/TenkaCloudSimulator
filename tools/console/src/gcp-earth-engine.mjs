const endpoint = '/_simulator/providers/gcp/earthengine/v1';

// Discovery is presentation only. The service checks its owner on every request.
export function earthEngineScope(value) {
  return value?.console === true && value.endpoint === endpoint && value.reference === '/_simulator/docs/gcp-earth-engine.html'
    && typeof value.project === 'string' && /^[a-z](?:[a-z0-9-]{0,61}[a-z0-9])?$/.test(value.project) ? value : null;
}

// maxSide is the most columns or rows of values that the page shows.
export const maxSide = 16;
export const statistics = ['mean', 'min', 'max', 'sum', 'count'];

const constant = constantValue => ({constantValue});
const invoke = (functionName, args) => ({functionInvocationValue: {functionName, arguments: args}});

// readNPY reads the array that the API writes: version 1.0, rows of records.
export function readNPY(buffer) {
  const view = new DataView(buffer), start = 10 + view.getUint16(8, true);
  const header = new TextDecoder().decode(buffer.slice(10, start));
  const [, height, width] = header.match(/'shape': \((\d+), (\d+)\)/).map(Number);
  const fields = [...header.matchAll(/\('([\w-]+)', '[<|]([iuf])(\d)'\)/g)].map(([, id, kind, size]) => ({id, size: Number(size),
    read: {i1: 'getInt8', i2: 'getInt16', i4: 'getInt32', i8: 'getBigInt64', u1: 'getUint8', u2: 'getUint16', u4: 'getUint32', f4: 'getFloat32', f8: 'getFloat64'}[kind + size]}));
  let at = start;
  return Array.from({length: height}, () => Array.from({length: width}, () => Object.fromEntries(fields.map(({id, size, read}) => {
    const value = view[read](at, true);
    at += size;
    return [id, Number(value)];
  }))));
}

// windowOf is a part of the pixel grid of a band, as a grid of its own.
function windowOf({crsCode, affineTransform: t}, {column, row, width, height}) {
  return {crsCode, dimensions: {width, height}, affineTransform: {...t, translateX: t.translateX + column * t.scaleX, translateY: t.translateY + row * t.scaleY}};
}

export function earthEngine(request, scope) {
  const project = 'projects/' + scope.project, assets = project + '/assets/';
  async function send(path, signal, method = 'GET', body) {
    return request(endpoint + '/' + path, {method, signal, redirect: 'error',
      ...(body && {headers: {'Content-Type': 'application/json'}, body: JSON.stringify(body)})});
  }
  const call = async (...args) => (await send(...args)).json();
  const compute = async (expression, signal) => (await call(project + '/value:compute', signal, 'POST', {expression})).result;
  return {
    // pathOf is the name of an asset in its project.
    pathOf: asset => asset.name.slice(assets.length),
    async list(folder, signal) {
      const all = [];
      let token = '';
      do {
        const page = await call(assets + folder + ':listAssets?pageToken=' + encodeURIComponent(token), signal);
        all.push(...page.assets);
        token = page.nextPageToken || '';
      } while (token);
      return all;
    },
    get: (path, signal) => call(assets + path, signal),
    createFolder: (path, signal) => call(project + '/assets?assetId=' + encodeURIComponent(path), signal, 'POST', {type: 'FOLDER'}),
    remove: (path, signal) => call(assets + path, signal, 'DELETE'),
    // importImage waits for nothing: the operation of the reply has ended.
    async importImage({path, uri, bands}, signal) {
      const names = bands.split(',').map(name => name.trim()).filter(Boolean);
      const operation = await call(project + '/image:import', signal, 'POST', {imageManifest: {name: assets + path,
        tilesets: [{id: 'source', sources: [{uris: [uri]}]}], bands: names.map((id, tilesetBandIndex) => ({id, tilesetId: 'source', tilesetBandIndex}))}});
      if (operation.error) throw new Error(operation.error.message);
    },
    // read returns the pixels of a region and their statistics, of one band or
    // of the normalized difference of two.
    async read(asset, bands, region, signal) {
      const {grid} = asset.bands[0], area = windowOf(grid, region), {scaleX, scaleY, translateX, translateY} = area.affineTransform;
      const values = {
        image: invoke('Image.load', {id: constant(asset.name)}),
        shown: bands.length === 1 ? invoke('Image.select', {input: {valueReference: 'image'}, bandSelectors: constant(bands)})
          : invoke('Image.normalizedDifference', {input: {valueReference: 'image'}, bandNames: constant(bands)}),
        region: invoke('GeometryConstructors.Rectangle', {geodesic: constant(false), crs: invoke('Projection', {crs: constant(grid.crsCode)}),
          coordinates: constant([translateX, translateY + region.height * scaleY, translateX + region.width * scaleX, translateY])}),
        statistics: {dictionaryValue: {values: Object.fromEntries(statistics.map(name => [name,
          invoke('Image.reduceRegion', {image: {valueReference: 'shown'}, reducer: invoke('Reducer.' + name, {}), geometry: {valueReference: 'region'}})]))}},
      };
      const pixels = await send(project + '/image:computePixels', signal, 'POST', {fileFormat: 'NPY', grid: area, expression: {result: 'shown', values}});
      const rows = readNPY(await pixels.arrayBuffer());
      const reduced = await compute({result: 'statistics', values}, signal), band = bands.length === 1 ? bands[0] : 'nd';
      return {band, bands, region, rows: rows.map(row => row.map(cell => cell[band])), statistics: statistics.map(name => ({name, value: reduced[name][band]}))};
    },
  };
}
