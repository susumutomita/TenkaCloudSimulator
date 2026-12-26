import React, {useEffect, useRef} from 'react';
import Alert from '@cloudscape-design/components/alert';
import Box from '@cloudscape-design/components/box';
import Button from '@cloudscape-design/components/button';
import Header from '@cloudscape-design/components/header';
import Modal from '@cloudscape-design/components/modal';
import SpaceBetween from '@cloudscape-design/components/space-between';
import SelectableTable from './selectable-table.jsx';
import {useLocale} from './i18n.jsx';

// off gives a button the reason why it cannot be used now. The button then
// keeps the focus of the keyboard, which a disabled button loses.
export const off = why => why ? {disabled: true, disabledReason: why} : {};
export const waiting = t => t('Wait until the change has ended.', '変更が終わるまで待ってください。');
export const incomplete = t => t('Complete the form first.', '先にフォームを入力してください。');

// PagedTable shows a list of usePages with its failure, its pages and a button
// that reads it again. With onSelect, one row can be selected.
export function PagedTable({label, rowName, pages, rowId, selected, onSelect, description, actions, empty, columns, variant = 'h3'}) {
  const {t} = useLocale();
  const select = !!onSelect;
  return <SpaceBetween size="s">
    <SelectableTable label={label} rowName={rowName} selectable={select} variant="embedded" wrapLines trackBy={rowId} ariaLabels={{tableLabel: label}}
      items={pages.items} columnDefinitions={columns} loading={pages.loading && !pages.known} loadingText={t('Loading: ', '読み込み中: ') + label}
      selectedItems={select ? pages.items.filter(item => rowId(item) === selected) : undefined}
      onSelectionChange={select ? ({detail}) => onSelect(detail.selectedItems[0]) : undefined}
      header={<Header variant={variant} description={description} actions={<SpaceBetween direction="horizontal" size="xs">
        <Button formAction="none" iconName="refresh" ariaLabel={t('Refresh: ', '更新: ') + label} onClick={() => pages.reload()}/>{actions}</SpaceBetween>}>{label}</Header>}
      empty={<Box textAlign="center" color="inherit">{pages.known ? empty : '—'}</Box>}
      footer={(pages.index > 0 || pages.more) && <SpaceBetween direction="horizontal" size="xs">
        <Button formAction="none" {...off(!pages.index && t('This is the first page.', '最初のページです。'))} ariaLabel={t('Previous page: ', '前のページ: ') + label} onClick={() => pages.show(pages.index - 1)}>{t('Previous', '前へ')}</Button>
        <Box padding={{top: 'xxs'}}>{t('Page ' + (pages.index + 1), (pages.index + 1) + ' ページ')}</Box>
        <Button formAction="none" {...off(!pages.more && t('This is the last page.', '最後のページです。'))} ariaLabel={t('Next page: ', '次のページ: ') + label} onClick={() => pages.show(pages.index + 1)}>{t('Next', '次へ')}</Button>
      </SpaceBetween>}/>
    {pages.error && <Alert type="error" header={t('This list could not be read: ', 'この一覧を読み込めませんでした: ') + label}>{pages.error.message}</Alert>}
  </SpaceBetween>;
}

// WriteMessage tells the result of the last change, also to a screen reader. It
// takes the focus of the keyboard if the change removed the control that had it.
export function WriteMessage({write}) {
  const box = useRef(null);
  useEffect(() => { if (write.message && document.activeElement === document.body) box.current.focus({preventScroll: true}); }, [write.message]);
  return <div ref={box} tabIndex={-1} role={write.message?.type === 'error' ? 'alert' : 'status'}>{write.message && <Alert type={write.message.type}>{write.message.text}</Alert>}</div>;
}

// Confirm asks before a change that cannot be undone.
export function Confirm({visible, title, action, onConfirm, onCancel, children}) {
  const {t} = useLocale();
  return <Modal visible={visible} header={title} closeAriaLabel={t('Close', '閉じる')} onDismiss={onCancel} footer={<Box float="right"><SpaceBetween direction="horizontal" size="xs">
    <Button formAction="none" variant="link" onClick={onCancel}>{t('Cancel', 'キャンセル')}</Button><Button formAction="none" variant="primary" onClick={onConfirm}>{action}</Button></SpaceBetween></Box>}>{children}</Modal>;
}
