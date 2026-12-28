import {build} from 'esbuild';
import {readFile,writeFile,readdir,mkdir} from 'node:fs/promises';
import {createHash} from 'node:crypto';
import path from 'node:path';
import {fileURLToPath} from 'node:url';
const root=path.dirname(fileURLToPath(import.meta.url));
const args=process.argv.slice(2);
const embedded=args.length===2&&args[0]==='--embedded-out'&&args[1].length>0;
if (args.length&&!embedded) throw new Error('Usage: node build.mjs [--embedded-out directory]');
const output=embedded?path.resolve(args[1]):path.resolve(root,'../../internal/server/web');
if(embedded) {
 const standalone=path.resolve(root,'../../internal/server/web');
 if(output===standalone||output.startsWith(standalone+path.sep))throw new Error('Embedded build requires a separate output directory');
 await mkdir(output,{recursive:true});
}
const filename=embedded?'embedded-console':'app';
// Cloudscape 3.0.1408 emits aria-orientation on a <nav>; ARIA navigation
// landmarks do not support it. Remove only that invalid attribute at build
// time, retaining the official component, controls and original license.
const navigationAriaFix={name:'valid-navigation-aria',setup(b){b.onLoad({filter:/app-layout\/visual-refresh\/mobile-toolbar\.js$/},async args=>{
 const source=await readFile(args.path,'utf8');const invalid='"aria-orientation": "horizontal", ';
 if(source.split(invalid).length!==2)throw Error('Review Cloudscape navigation ARIA workaround against the new version');
 return {contents:source.replace(invalid,''),loader:'js'};
})}};
// xterm.js 6.0.0 colours its cells and its scrollbar with style attributes and <style>
// elements, which the Content Security Policy of the console refuses. An element with the
// nonce of the page is allowed, and so is the text of an attribute as a property.
const terminalStyles={name:'terminal-styles',setup(b){b.onLoad({filter:/@xterm\/xterm\/lib\/xterm\.mjs$/},async args=>{
 let contents=await readFile(args.path,'utf8');
 for(const [places,found,allowed] of [
  [1,/(\w+)\.setAttribute\("style",(`[^`]*`)\)/g,'$1.style.cssText=$2'],
  [3,/([\w.]+)\.createElement\("style"\)/g,'Object.assign($1.createElement("style"),{nonce:document.querySelector(\'meta[name="editor-style-nonce"]\')?.content??""})'],
 ]){
  if(contents.match(found)?.length!==places)throw Error('Review the xterm.js style workaround against the new version');
  contents=contents.replace(found,allowed);
 }
 return {contents,loader:'js'};
})}};
// A screen reader needs the name of the table and of the row on the controls
// that select rows. SelectableTable is the only component that shows these
// controls, and its two names come first in the tag so that the build finds a
// table without them.
const namedRowSelection={name:'named-row-selection',setup(b){b.onLoad({filter:/\.(?:jsx|mjs|js)$/},async args=>{
 if(path.dirname(args.path)!==path.join(root,'src')||path.basename(args.path)==='selectable-table.jsx')return;
 const source=await readFile(args.path,'utf8');
 const wrong=/\bselectionType\b|<SelectableTable\b(?!\s+label=\{[^{}]+\}\s+rowName=\{)/.exec(source);
 if(!wrong)return;
 const line=source.slice(0,wrong.index).split('\n').length;
 return {errors:[{text:'Select rows only with <SelectableTable label={name of the table} rowName={row => name or ID of the row} from ./selectable-table.jsx, the two names first',
  location:{file:path.relative(root,args.path),line,lineText:source.split('\n')[line-1]}}]};
})}};
// Use a fixed virtual output path so embedded provenance is independent of the staging directory.
const esbuildOutput=embedded?path.join(root,'embedded-dist'):output;
const result=await build({plugins:[navigationAriaFix,terminalStyles,namedRowSelection],absWorkingDir:root,entryPoints:[embedded?'src/embed.jsx':'src/main.jsx'],outfile:path.join(esbuildOutput,filename+'.js'),write:!embedded,bundle:true,minify:true,format:embedded?'esm':'iife',platform:'browser',target:['es2022'],metafile:true,legalComments:'external',define:{'process.env.NODE_ENV':'"production"',...(embedded?{TENKA_CONSOLE_EMBED_ONLY:'true'}:{})},loader:{'.woff':'dataurl','.woff2':'dataurl','.ttf':'dataurl','.svg':'dataurl','.png':'dataurl'}});
if(embedded)for(const file of result.outputFiles)await writeFile(path.join(output,path.basename(file.path)),file.contents);
const inputs=Object.keys(result.metafile.inputs);
for(const required of ['node_modules/@cloudscape-design/components/app-layout/','node_modules/@cloudscape-design/components/table/','node_modules/@cloudscape-design/global-styles/'])if(!inputs.some(p=>p.includes(required)))throw Error('Missing actual Cloudscape input: '+required);
await writeFile(path.join(embedded?output:root,'bundle-inputs.json'),JSON.stringify(result.metafile,null,2)+'\n');
const packages=new Map();
for(const input of inputs){if(!input.includes('node_modules/'))continue;let dir=path.dirname(path.join(root,input));while(dir!==path.dirname(dir)){try{const pkg=JSON.parse(await readFile(path.join(dir,'package.json'),'utf8'));if(pkg.name){packages.set(pkg.name,{dir,pkg});break}}catch(e){if(e.code!=='ENOENT')throw e;}dir=path.dirname(dir);}}
const inventory=[],notices=['Cloudscape console: original package licenses and notices for actual bundle inputs.\nBuild modification: @cloudscape-design/components 3.0.1408 app-layout/visual-refresh/mobile-toolbar.js has the invalid aria-orientation attribute removed from its nav landmark. @xterm/xterm 6.0.0 lib/xterm.mjs gives its style elements the nonce of the page and sets the style of a cell as a property. See tools/console/build.mjs. Original component and license notices are retained.\n'];
for(const [name,{dir,pkg}] of [...packages].sort()){
 const files=(await readdir(dir)).filter(n=>/license|licence|notice|copying/i.test(n));if(!files.length)throw Error('No original notice for '+name);
 const evidence=[];notices.push('\n'+'='.repeat(70)+'\n'+name+'@'+pkg.version+'\nLicense: '+pkg.license+'\n');
 for(const file of files){const data=await readFile(path.join(dir,file),'utf8');notices.push('\n--- '+file+' ---\n'+data+'\n');evidence.push({file,sha256:createHash('sha256').update(data).digest('hex')});}
 inventory.push({name,version:pkg.version,license:pkg.license,evidence});
}
const text=notices.join('');
if(embedded) {
 await writeFile(path.join(output,'CONSOLE-NOTICES.txt'),text);
 await writeFile(path.join(output,'console-packages.json'),JSON.stringify(inventory,null,2)+'\n');
} else {
 for(const relative of ['third_party/CONSOLE-NOTICES.txt','internal/legal/assets/CONSOLE-NOTICES.txt']) await writeFile(path.resolve(root,'../..',relative),text);
 await writeFile(path.resolve(root,'../../third_party/console-packages.json'),JSON.stringify(inventory,null,2)+'\n');
}
const assets={};for(const file of ['.js','.css','.js.LEGAL.txt','.css.LEGAL.txt'].map(suffix=>filename+suffix)){try{assets[file]=createHash('sha256').update(await readFile(path.join(output,file))).digest('hex')}catch(e){if(e.code!=='ENOENT')throw e;}}
await writeFile(path.join(embedded?output:root,'bundle-digests.json'),JSON.stringify(assets,null,2)+'\n');
console.log('Verified real Cloudscape component inputs and original notices:',inventory.length,'packages',assets);
