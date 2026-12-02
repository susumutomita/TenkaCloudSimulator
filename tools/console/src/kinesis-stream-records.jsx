import React, {useEffect, useRef, useState} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Container from '@cloudscape-design/components/container';
import FormField from '@cloudscape-design/components/form-field';
import Header from '@cloudscape-design/components/header';
import Input from '@cloudscape-design/components/input';
import Select from '@cloudscape-design/components/select';
import SpaceBetween from '@cloudscape-design/components/space-between';
import Table from '@cloudscape-design/components/table';
import Textarea from '@cloudscape-design/components/textarea';

export default function KinesisStreamRecords({stream, region, request, busy, write, t}) {
  const active = useRef(null);
  const [working, setWorking] = useState(false);
  const [error, setError] = useState('');
  const [shards, setShards] = useState([]);
  const [page, setPage] = useState('');
  const [selected, setSelected] = useState('');
  const [cursor, setCursor] = useState('');
  const [records, setRecords] = useState(null);
  const [partition, setPartition] = useState('');
  const [data, setData] = useState('');
  const [receipt, setReceipt] = useState(null);
  useEffect(() => () => active.current?.abort(), []);
  const disabled = busy || working;

  async function send(op, input, signal) {
    const res = await request('/', {method: 'POST', signal, headers: {'Content-Type': 'application/x-amz-json-1.1', 'X-Amz-Target': 'Kinesis_20131202.' + op, 'X-Simulator-Region': region}, body: JSON.stringify(input)});
    const body = await res.json();
    if (!res.ok) throw Error(body.message || body.Message || ('HTTP ' + res.status));
    return body;
  }
  async function run(action, updating = false) {
    if (active.current || disabled) return;
    const finish = updating ? write() : null;
    if (updating && !finish) return;
    const controller = new AbortController();
    active.current = controller;
    setWorking(true);
    setError('');
    try { await action(controller.signal); }
    catch (e) { if (!controller.signal.aborted) setError(e.message); }
    finally {
      if (!controller.signal.aborted) setWorking(false);
      if (active.current === controller) active.current = null;
      finish?.();
    }
  }
  function selectShard(id) {
    setSelected(id);
    setCursor('');
    setRecords(null);
  }
  function list(more) {
    run(async signal => {
      const input = more ? {NextToken: page} : {StreamARN: stream.StreamARN};
      const result = await send('ListShards', {...input, MaxResults: 25}, signal);
      if (signal.aborted) return;
      const items = (more ? shards : []).concat(result.Shards.map(s => ({label: s.ShardId, value: s.ShardId})));
      setShards(items);
      setPage(result.NextToken || '');
      if (!more) selectShard(items[0]?.value || '');
    });
  }
  function read(next) {
    run(async signal => {
      const position = next ? cursor : (await send('GetShardIterator', {StreamARN: stream.StreamARN, ShardId: selected, ShardIteratorType: 'TRIM_HORIZON'}, signal)).ShardIterator;
      const result = await send('GetRecords', {StreamARN: stream.StreamARN, ShardIterator: position, Limit: 25}, signal);
      if (!signal.aborted) { setCursor(result.NextShardIterator); setRecords(result.Records); }
    });
  }
  function put() {
    setReceipt(null);
    run(async signal => {
      const result = await send('PutRecord', {StreamARN: stream.StreamARN, PartitionKey: partition, Data: data}, signal);
      if (!signal.aborted) setReceipt(result);
    }, true);
  }
  return <Container header={<Header variant="h2">{t('Stream records','ストリームレコード')}</Header>}>
    <SpaceBetween size="m">
      {error && <Alert type="error">{error}</Alert>}
      <FormField label={t('Partition key','パーティションキー')} controlId="kds-partition"><Input controlId="kds-partition" value={partition} disabled={disabled} onChange={e => setPartition(e.detail.value)}/></FormField>
      <FormField label={t('Record data (base64)','レコードデータ (base64)')} controlId="kds-data"><Textarea controlId="kds-data" value={data} disabled={disabled} onChange={e => setData(e.detail.value)}/></FormField>
      <Button disabled={disabled || !partition || stream.EncryptionType !== 'NONE'} onClick={put}>{t('Put record','レコードを書き込む')}</Button>
      {receipt && <Box role="status">{t('Record written','書き込み済みレコード')} {receipt.SequenceNumber} · {receipt.ShardId}</Box>}
      <SpaceBetween size="xs" direction="horizontal"><Button disabled={disabled} onClick={() => list(false)}>{t('Load shards','シャードを読み込む')}</Button>
        {page && <Button disabled={disabled} onClick={() => list(true)}>{t('Load more shards','次のシャードを読み込む')}</Button>}</SpaceBetween>
      {shards.length > 0 && <FormField label={t('Shard','シャード')} controlId="kds-shard"><Select controlId="kds-shard" options={shards} selectedOption={shards.find(s => s.value === selected) || null} disabled={disabled} onChange={e => selectShard(e.detail.selectedOption.value)}/></FormField>}
      {selected && <SpaceBetween size="xs" direction="horizontal"><Button disabled={disabled} onClick={() => read(false)}>{t('Read from oldest','最古から読み取る')}</Button>
        {cursor && <Button disabled={disabled} onClick={() => read(true)}>{t('Read next records','次のレコードを読み取る')}</Button>}</SpaceBetween>}
      {records && <Table variant="embedded" wrapLines items={records} trackBy="SequenceNumber" ariaLabels={{tableLabel: t('Records in shard','シャードのレコード')}}
        empty={<Box textAlign="center">{t('No records at this position.','この位置にはレコードがありません。')}</Box>}
        columnDefinitions={[
          {id:'sequence',header:t('Sequence number','シーケンス番号'),cell:r=>r.SequenceNumber},
          {id:'key',header:t('Partition key','パーティションキー'),cell:r=><span className="catalog-key">{r.PartitionKey}</span>},
          {id:'data',header:t('Data (base64)','データ (base64)'),cell:r=><span className="catalog-key">{r.Data}</span>},
        ]}/>}
    </SpaceBetween>
  </Container>;
}
