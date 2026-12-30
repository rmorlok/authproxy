import{j as t}from"./jsx-runtime-D_zvdyIk.js";import{r as p}from"./index-EUc_foDS.js";import{u as Ue,d as y,I as Co,J as nn,K as yo,L as vo,M as So,N as jo,O as wo,Q as ko,T as Io,U as Eo,e as $t,G as Bt,w as Ht,H as Ut,f as U,h as tn,V as Ao,s as Po,j as Ro,k as Lo,W as To,E as Mo,X as No,C as Do,p as zo,v as Fo,x as Oo,q as $o,F as Bo,y as Ho,z as Uo,A as Vo,Y as Go,Z as _o,_ as Wo,$ as qo,c as Yo,a0 as Ko,P as Xo,B as Jo,a1 as Qo,a as Zo,b as er,a2 as nr}from"./connectionPresentation-BDWp0y0X.js";import{i as Te,b as on,a as Ne,C as Ve}from"./connections-CdRAyCQU.js";import{m as w,c as tr}from"./theme-hvL5gVR4.js";import{N as rn,d as or,b as rr,n as sr,a as ar,c as V}from"./resources-B5hSdxkr.js";import{L as sn,T as ir,B as cr,D as lr,A as dr,E as Vt,G as M,a as ur}from"./ConnectionFormStep-DzwM84sW.js";import{L as pr,I as mr,C as gr,a as fr}from"./ConnectionCard-B4S0Th84.js";import{c as Ge}from"./createSvgIcon-BMDQxrRr.js";import{b as Gt,O as hr,L as _t,a as br,R as xr,c as an}from"./chunk-Z7SQORRT-YU2bbGM9.js";import{c as Cr,e as De,f as yr,g as cn,P as vr,b as ne,B as _}from"./Button-fA7yXJ2d.js";import{g as Wt,u as Sr,T as E}from"./Typography-CGxajAAF.js";import{u as Re,g as _e,a as We,b as qt,n as T,d as qe,s as $,A as Ye,B as Ke,o as W,p as X,K as ln,L as jr}from"./createSimplePaletteValueFilter-vlRib92v.js";import{f as wr,o as Me,G as kr,e as te,M as dn,D as un,a as pn,b as mn,d as Ir}from"./MenuItem-DCL9PU9l.js";import{A as K,C as Xe}from"./Container-X_SBcw-g.js";import{B as R,C as ze}from"./Box-DlI1gX_R.js";import{I as Er}from"./IconButton-wWVHbFiK.js";import{u as Ar,A as Pr,C as Yt,b as Rr,c as Lr}from"./ConnectorDetail-B2A0aXbm.js";import{C as Kt,a as Xt}from"./ConnectorCard-D4_GAYWr.js";import{u as Tr}from"./Chip-D_iQVNSd.js";import"./Close-BZKg47q_.js";import"./useThemeProps-CzpcKR7g.js";import"./Stack-RyLF_R7R.js";import"./CardActions-CNabNwCO.js";import"./index-uwacJP3o.js";import"./index-DSLASlGB.js";function gn(e){return e.substring(2).toLowerCase()}function Mr(e,n){return n.documentElement.clientWidth<e.clientX||n.documentElement.clientHeight<e.clientY}function Nr(e){const{children:n,disableReactTree:o=!1,mouseEvent:r="onClick",onClickAway:i,touchEvent:d="onTouchEnd"}=e,g=p.useRef(!1),f=p.useRef(null),u=p.useRef(!1),b=p.useRef(!1);p.useEffect(()=>(setTimeout(()=>{u.current=!0},0),()=>{u.current=!1}),[]);const m=Cr(wr(n),f),c=De(a=>{const s=b.current;b.current=!1;const k=Me(f.current);if(!u.current||!f.current||"clientX"in a&&Mr(a,k))return;if(g.current){g.current=!1;return}let h;a.composedPath?h=a.composedPath().includes(f.current):h=!k.documentElement.contains(a.target)||f.current.contains(a.target),!h&&(o||!s)&&i(a)}),P=a=>s=>{b.current=!0;const k=n.props[a];k&&k(s)},v={ref:m};return d!==!1&&(v[d]=P(d)),p.useEffect(()=>{if(d!==!1){const a=gn(d),s=Me(f.current),k=()=>{g.current=!0};return s.addEventListener(a,c),s.addEventListener("touchmove",k),()=>{s.removeEventListener(a,c),s.removeEventListener("touchmove",k)}}},[c,d]),r!==!1&&(v[r]=P(r)),p.useEffect(()=>{if(r!==!1){const a=gn(r),s=Me(f.current);return s.addEventListener(a,c),()=>{s.removeEventListener(a,c)}}},[c,r]),p.cloneElement(n,v)}const Fe=typeof Wt({})=="function",Dr=(e,n)=>({WebkitFontSmoothing:"antialiased",MozOsxFontSmoothing:"grayscale",boxSizing:"border-box",WebkitTextSizeAdjust:"100%",...n&&!e.vars&&{colorScheme:e.palette.mode}}),zr=e=>({color:(e.vars||e).palette.text.primary,...e.typography.body1,backgroundColor:(e.vars||e).palette.background.default,"@media print":{backgroundColor:(e.vars||e).palette.common.white}}),Jt=(e,n=!1)=>{var d,g;const o={};n&&e.colorSchemes&&typeof e.getColorSchemeSelector=="function"&&Object.entries(e.colorSchemes).forEach(([f,u])=>{var m,c;const b=e.getColorSchemeSelector(f);b.startsWith("@")?o[b]={":root":{colorScheme:(m=u.palette)==null?void 0:m.mode}}:o[b.replace(/\s*&/,"")]={colorScheme:(c=u.palette)==null?void 0:c.mode}});let r={html:Dr(e,n),"*, *::before, *::after":{boxSizing:"inherit"},"strong, b":{fontWeight:e.typography.fontWeightBold},body:{margin:0,...zr(e),"&::backdrop":{backgroundColor:(e.vars||e).palette.background.default}},...o};const i=(g=(d=e.components)==null?void 0:d.MuiCssBaseline)==null?void 0:g.styleOverrides;return i&&(r=[r,i]),r},Pe="mui-ecs",Fr=e=>{const n=Jt(e,!1),o=Array.isArray(n)?n[0]:n;return!e.vars&&o&&(o.html[`:root:has(${Pe})`]={colorScheme:e.palette.mode}),e.colorSchemes&&Object.entries(e.colorSchemes).forEach(([r,i])=>{var g,f;const d=e.getColorSchemeSelector(r);d.startsWith("@")?o[d]={[`:root:not(:has(.${Pe}))`]:{colorScheme:(g=i.palette)==null?void 0:g.mode}}:o[d.replace(/\s*&/,"")]={[`&:not(:has(.${Pe}))`]:{colorScheme:(f=i.palette)==null?void 0:f.mode}}}),n},Or=Wt(Fe?({theme:e,enableColorScheme:n})=>Jt(e,n):({theme:e})=>Fr(e));function $r(e){const n=Re({props:e,name:"MuiCssBaseline"}),{children:o,enableColorScheme:r=!1}=n;return t.jsxs(p.Fragment,{children:[Fe&&t.jsx(Or,{enableColorScheme:r}),!Fe&&!r&&t.jsx("span",{className:Pe,style:{display:"none"}}),o]})}function Br(e){return _e("MuiLinearProgress",e)}We("MuiLinearProgress",["root","colorPrimary","colorSecondary","determinate","indeterminate","buffer","query","dashed","dashedColorPrimary","dashedColorSecondary","bar","bar1","bar2","barColorPrimary","barColorSecondary","bar1Indeterminate","bar1Determinate","bar1Buffer","bar2Indeterminate","bar2Buffer"]);const Oe=4,$e=Ye`
  0% {
    left: -35%;
    right: 100%;
  }

  60% {
    left: 100%;
    right: -90%;
  }

  100% {
    left: 100%;
    right: -90%;
  }
`,Hr=typeof $e!="string"?Ke`
        animation: ${$e} 2.1s cubic-bezier(0.65, 0.815, 0.735, 0.395) infinite;
      `:null,Be=Ye`
  0% {
    left: -200%;
    right: 100%;
  }

  60% {
    left: 107%;
    right: -8%;
  }

  100% {
    left: 107%;
    right: -8%;
  }
`,Ur=typeof Be!="string"?Ke`
        animation: ${Be} 2.1s cubic-bezier(0.165, 0.84, 0.44, 1) 1.15s infinite;
      `:null,He=Ye`
  0% {
    opacity: 1;
    background-position: 0 -23px;
  }

  60% {
    opacity: 0;
    background-position: 0 -23px;
  }

  100% {
    opacity: 1;
    background-position: -200px -23px;
  }
`,Vr=typeof He!="string"?Ke`
        animation: ${He} 3s infinite linear;
      `:null,Gr=e=>{const{classes:n,variant:o,color:r}=e,i={root:["root",`color${T(r)}`,o],dashed:["dashed",`dashedColor${T(r)}`],bar1:["bar","bar1",`barColor${T(r)}`,(o==="indeterminate"||o==="query")&&"bar1Indeterminate",o==="determinate"&&"bar1Determinate",o==="buffer"&&"bar1Buffer"],bar2:["bar","bar2",o!=="buffer"&&`barColor${T(r)}`,o==="buffer"&&`color${T(r)}`,(o==="indeterminate"||o==="query")&&"bar2Indeterminate",o==="buffer"&&"bar2Buffer"]};return qe(i,Br,n)},Je=(e,n)=>e.vars?e.vars.palette.LinearProgress[`${n}Bg`]:e.palette.mode==="light"?e.lighten(e.palette[n].main,.62):e.darken(e.palette[n].main,.5),_r=$("span",{name:"MuiLinearProgress",slot:"Root",overridesResolver:(e,n)=>{const{ownerState:o}=e;return[n.root,n[`color${T(o.color)}`],n[o.variant]]}})(W(({theme:e})=>({position:"relative",overflow:"hidden",display:"block",height:4,zIndex:0,"@media print":{colorAdjust:"exact"},variants:[...Object.entries(e.palette).filter(X()).map(([n])=>({props:{color:n},style:{backgroundColor:Je(e,n)}})),{props:({ownerState:n})=>n.color==="inherit"&&n.variant!=="buffer",style:{"&::before":{content:'""',position:"absolute",left:0,top:0,right:0,bottom:0,backgroundColor:"currentColor",opacity:.3}}},{props:{variant:"buffer"},style:{backgroundColor:"transparent"}},{props:{variant:"query"},style:{transform:"rotate(180deg)"}}]}))),Wr=$("span",{name:"MuiLinearProgress",slot:"Dashed",overridesResolver:(e,n)=>{const{ownerState:o}=e;return[n.dashed,n[`dashedColor${T(o.color)}`]]}})(W(({theme:e})=>({position:"absolute",marginTop:0,height:"100%",width:"100%",backgroundSize:"10px 10px",backgroundPosition:"0 -23px",variants:[{props:{color:"inherit"},style:{opacity:.3,backgroundImage:"radial-gradient(currentColor 0%, currentColor 16%, transparent 42%)"}},...Object.entries(e.palette).filter(X()).map(([n])=>{const o=Je(e,n);return{props:{color:n},style:{backgroundImage:`radial-gradient(${o} 0%, ${o} 16%, transparent 42%)`}}})]})),Vr||{animation:`${He} 3s infinite linear`}),qr=$("span",{name:"MuiLinearProgress",slot:"Bar1",overridesResolver:(e,n)=>{const{ownerState:o}=e;return[n.bar,n.bar1,n[`barColor${T(o.color)}`],(o.variant==="indeterminate"||o.variant==="query")&&n.bar1Indeterminate,o.variant==="determinate"&&n.bar1Determinate,o.variant==="buffer"&&n.bar1Buffer]}})(W(({theme:e})=>({width:"100%",position:"absolute",left:0,bottom:0,top:0,transition:"transform 0.2s linear",transformOrigin:"left",variants:[{props:{color:"inherit"},style:{backgroundColor:"currentColor"}},...Object.entries(e.palette).filter(X()).map(([n])=>({props:{color:n},style:{backgroundColor:(e.vars||e).palette[n].main}})),{props:{variant:"determinate"},style:{transition:`transform .${Oe}s linear`}},{props:{variant:"buffer"},style:{zIndex:1,transition:`transform .${Oe}s linear`}},{props:({ownerState:n})=>n.variant==="indeterminate"||n.variant==="query",style:{width:"auto"}},{props:({ownerState:n})=>n.variant==="indeterminate"||n.variant==="query",style:Hr||{animation:`${$e} 2.1s cubic-bezier(0.65, 0.815, 0.735, 0.395) infinite`}}]}))),Yr=$("span",{name:"MuiLinearProgress",slot:"Bar2",overridesResolver:(e,n)=>{const{ownerState:o}=e;return[n.bar,n.bar2,n[`barColor${T(o.color)}`],(o.variant==="indeterminate"||o.variant==="query")&&n.bar2Indeterminate,o.variant==="buffer"&&n.bar2Buffer]}})(W(({theme:e})=>({width:"100%",position:"absolute",left:0,bottom:0,top:0,transition:"transform 0.2s linear",transformOrigin:"left",variants:[...Object.entries(e.palette).filter(X()).map(([n])=>({props:{color:n},style:{"--LinearProgressBar2-barColor":(e.vars||e).palette[n].main}})),{props:({ownerState:n})=>n.variant!=="buffer"&&n.color!=="inherit",style:{backgroundColor:"var(--LinearProgressBar2-barColor, currentColor)"}},{props:({ownerState:n})=>n.variant!=="buffer"&&n.color==="inherit",style:{backgroundColor:"currentColor"}},{props:{color:"inherit"},style:{opacity:.3}},...Object.entries(e.palette).filter(X()).map(([n])=>({props:{color:n,variant:"buffer"},style:{backgroundColor:Je(e,n),transition:`transform .${Oe}s linear`}})),{props:({ownerState:n})=>n.variant==="indeterminate"||n.variant==="query",style:{width:"auto"}},{props:({ownerState:n})=>n.variant==="indeterminate"||n.variant==="query",style:Ur||{animation:`${Be} 2.1s cubic-bezier(0.165, 0.84, 0.44, 1) 1.15s infinite`}}]}))),Kr=p.forwardRef(function(n,o){const r=Re({props:n,name:"MuiLinearProgress"}),{className:i,color:d="primary",value:g,valueBuffer:f,variant:u="indeterminate",...b}=r,m={...r,color:d,variant:u},c=Gr(m),P=Tr(),v={},a={bar1:{},bar2:{}};if((u==="determinate"||u==="buffer")&&g!==void 0){v["aria-valuenow"]=Math.round(g),v["aria-valuemin"]=0,v["aria-valuemax"]=100;let s=g-100;P&&(s=-s),a.bar1.transform=`translateX(${s}%)`}if(u==="buffer"&&f!==void 0){let s=(f||0)-100;P&&(s=-s),a.bar2.transform=`translateX(${s}%)`}return t.jsxs(_r,{className:qt(c.root,i),ownerState:m,role:"progressbar",...v,ref:o,...b,children:[u==="buffer"?t.jsx(Wr,{className:c.dashed,ownerState:m}):null,t.jsx(qr,{className:c.bar1,ownerState:m,style:a.bar1}),u==="determinate"?null:t.jsx(Yr,{className:c.bar2,ownerState:m,style:a.bar2})]})});function Xr(e={}){const{autoHideDuration:n=null,disableWindowBlurListener:o=!1,onClose:r,open:i,resumeHideDuration:d}=e,g=yr();p.useEffect(()=>{if(!i)return;function h(C){C.defaultPrevented||C.key==="Escape"&&(r==null||r(C,"escapeKeyDown"))}return document.addEventListener("keydown",h),()=>{document.removeEventListener("keydown",h)}},[i,r]);const f=De((h,C)=>{r==null||r(h,C)}),u=De(h=>{!r||h==null||g.start(h,()=>{f(null,"timeout")})});p.useEffect(()=>(i&&u(n),g.clear),[i,n,u,g]);const b=h=>{r==null||r(h,"clickaway")},m=g.clear,c=p.useCallback(()=>{n!=null&&u(d??n*.5)},[n,d,u]),P=h=>C=>{const j=h.onBlur;j==null||j(C),c()},v=h=>C=>{const j=h.onFocus;j==null||j(C),m()},a=h=>C=>{const j=h.onMouseEnter;j==null||j(C),m()},s=h=>C=>{const j=h.onMouseLeave;j==null||j(C),c()};return p.useEffect(()=>{if(!o&&i)return window.addEventListener("focus",c),window.addEventListener("blur",m),()=>{window.removeEventListener("focus",c),window.removeEventListener("blur",m)}},[o,i,c,m]),{getRootProps:(h={})=>{const C={...cn(e),...cn(h)};return{role:"presentation",...h,...C,onBlur:P(C),onFocus:v(C),onMouseEnter:a(C),onMouseLeave:s(C)}},onClickAway:b}}function Jr(e){return _e("MuiSnackbarContent",e)}We("MuiSnackbarContent",["root","message","action"]);const Qr=e=>{const{classes:n}=e;return qe({root:["root"],action:["action"],message:["message"]},Jr,n)},Zr=$(vr,{name:"MuiSnackbarContent",slot:"Root"})(W(({theme:e})=>{const n=e.palette.mode==="light"?.8:.98;return{...e.typography.body2,color:e.vars?e.vars.palette.SnackbarContent.color:e.palette.getContrastText(ln(e.palette.background.default,n)),backgroundColor:e.vars?e.vars.palette.SnackbarContent.bg:ln(e.palette.background.default,n),display:"flex",alignItems:"center",flexWrap:"wrap",padding:"6px 16px",flexGrow:1,[e.breakpoints.up("sm")]:{flexGrow:"initial",minWidth:288}}})),es=$("div",{name:"MuiSnackbarContent",slot:"Message"})({padding:"8px 0"}),ns=$("div",{name:"MuiSnackbarContent",slot:"Action"})({display:"flex",alignItems:"center",marginLeft:"auto",paddingLeft:16,marginRight:-8}),ts=p.forwardRef(function(n,o){const r=Re({props:n,name:"MuiSnackbarContent"}),{action:i,className:d,message:g,role:f="alert",...u}=r,b=r,m=Qr(b);return t.jsxs(Zr,{role:f,elevation:6,className:qt(m.root,d),ownerState:b,ref:o,...u,children:[t.jsx(es,{className:m.message,ownerState:b,children:g}),i?t.jsx(ns,{className:m.action,ownerState:b,children:i}):null]})});function os(e){return _e("MuiSnackbar",e)}We("MuiSnackbar",["root","anchorOriginTopCenter","anchorOriginBottomCenter","anchorOriginTopRight","anchorOriginBottomRight","anchorOriginTopLeft","anchorOriginBottomLeft"]);const rs=e=>{const{classes:n,anchorOrigin:o}=e,r={root:["root",`anchorOrigin${T(o.vertical)}${T(o.horizontal)}`]};return qe(r,os,n)},ss=$("div",{name:"MuiSnackbar",slot:"Root",overridesResolver:(e,n)=>{const{ownerState:o}=e;return[n.root,n[`anchorOrigin${T(o.anchorOrigin.vertical)}${T(o.anchorOrigin.horizontal)}`]]}})(W(({theme:e})=>({zIndex:(e.vars||e).zIndex.snackbar,position:"fixed",display:"flex",left:8,right:8,justifyContent:"center",alignItems:"center",variants:[{props:({ownerState:n})=>n.anchorOrigin.vertical==="top",style:{top:8,[e.breakpoints.up("sm")]:{top:24}}},{props:({ownerState:n})=>n.anchorOrigin.vertical!=="top",style:{bottom:8,[e.breakpoints.up("sm")]:{bottom:24}}},{props:({ownerState:n})=>n.anchorOrigin.horizontal==="left",style:{justifyContent:"flex-start",[e.breakpoints.up("sm")]:{left:24,right:"auto"}}},{props:({ownerState:n})=>n.anchorOrigin.horizontal==="right",style:{justifyContent:"flex-end",[e.breakpoints.up("sm")]:{right:24,left:"auto"}}},{props:({ownerState:n})=>n.anchorOrigin.horizontal==="center",style:{[e.breakpoints.up("sm")]:{left:"50%",right:"auto",transform:"translateX(-50%)"}}}]}))),as=p.forwardRef(function(n,o){const r=Re({props:n,name:"MuiSnackbar"}),i=Sr(),d={enter:i.transitions.duration.enteringScreen,exit:i.transitions.duration.leavingScreen},{action:g,anchorOrigin:{vertical:f,horizontal:u}={vertical:"bottom",horizontal:"left"},autoHideDuration:b=null,children:m,className:c,ClickAwayListenerProps:P,ContentProps:v,disableWindowBlurListener:a=!1,message:s,onBlur:k,onClose:h,onFocus:C,onMouseEnter:j,onMouseLeave:Q,open:B,resumeHideDuration:Z,slots:x={},slotProps:I={},TransitionComponent:l,transitionDuration:S=d,TransitionProps:{onEnter:D,onExited:q,...Y}={},...to}=r,H={...r,anchorOrigin:{vertical:f,horizontal:u},autoHideDuration:b,disableWindowBlurListener:a,TransitionComponent:l,transitionDuration:S},oo=rs(H),{getRootProps:ro,onClickAway:so}=Xr({...H}),[ao,Ze]=p.useState(!0),io=L=>{Ze(!0),q&&q(L)},co=(L,N)=>{Ze(!1),D&&D(L,N)},ee={slots:{transition:l,...x},slotProps:{content:v,clickAwayListener:P,transition:Y,...I}},[lo,uo]=ne("root",{ref:o,className:[oo.root,c],elementType:ss,getSlotProps:ro,externalForwardedProps:{...ee,...to},ownerState:H}),[po,{ownerState:mo,...go}]=ne("clickAwayListener",{elementType:Nr,externalForwardedProps:ee,getSlotProps:L=>({onClickAway:(...N)=>{var en;const F=N[0];(en=L.onClickAway)==null||en.call(L,...N),!(F!=null&&F.defaultMuiPrevented)&&so(...N)}}),ownerState:H}),[fo,ho]=ne("content",{elementType:ts,shouldForwardComponentProp:!0,externalForwardedProps:ee,additionalProps:{message:s,action:g},ownerState:H}),[bo,xo]=ne("transition",{elementType:kr,externalForwardedProps:ee,getSlotProps:L=>({onEnter:(...N)=>{var F;(F=L.onEnter)==null||F.call(L,...N),co(...N)},onExited:(...N)=>{var F;(F=L.onExited)==null||F.call(L,...N),io(...N)}}),additionalProps:{appear:!0,in:B,timeout:S,direction:f==="top"?"down":"up"},ownerState:H});return!B&&ao?null:t.jsx(po,{...go,...x.clickAwayListener&&{ownerState:mo},children:t.jsx(lo,{...uo,children:t.jsx(bo,{...xo,children:m||t.jsx(fo,{...ho})})})})}),is=Ge(t.jsx("path",{d:"M6 2v6h.01L6 8.01 10 12l-4 4 .01.01H6V22h12v-5.99h-.01L18 16l-4-4 4-3.99-.01-.01H18V2zm10 14.5V20H8v-3.5l4-4zm-4-5-4-4V4h8v3.5z"})),cs=Ge(t.jsx("path",{d:"M12 22c1.1 0 2-.9 2-2h-4c0 1.1.9 2 2 2m6-6v-5c0-3.07-1.63-5.64-4.5-6.32V4c0-.83-.67-1.5-1.5-1.5s-1.5.67-1.5 1.5v.68C7.64 5.36 6 7.92 6 11v5l-2 2v1h16v-1zm-2 1H8v-6c0-2.48 1.51-4.5 4-4.5s4 2.02 4 4.5z"})),ls=Ge([t.jsx("path",{d:"M12 5.99 19.53 19H4.47zM12 2 1 21h22z"},"0"),t.jsx("path",{d:"M13 16h-2v2h2zm0-6h-2v5h2z"},"1")]),ds=e=>e.spec.level===rn.ERROR?t.jsx(Vt,{color:"error",fontSize:"small"}):e.spec.level===rn.WARNING?t.jsx(ls,{color:"warning",fontSize:"small"}):t.jsx(mr,{color:"info",fontSize:"small"}),us=e=>{try{const n=new URL(e,window.location.origin);return n.origin!==window.location.origin?null:`${n.pathname}${n.search}${n.hash}`}catch{return null}},Qt=()=>{const e=Ue(),n=Gt(),o=y(So),[r,i]=p.useState(null),[d,g]=p.useState(null),f=!!r,u=!!d,b=y(jo),m=y(wo),c=y(ko),P=y(Io),v=y(Eo),a=p.useMemo(()=>m.filter(x=>!x.status.viewed).map(x=>x.metadata.id),[m]);p.useEffect(()=>{o&&c==="idle"&&e(Co())},[o,e,c]);const s=x=>{i(x.currentTarget)},k=()=>{i(null)},h=()=>{k(),e(vo())},C=x=>{g(x.currentTarget),a.length>0&&e(yo(a))},j=()=>{g(null)},Q=x=>{var S;const I=(S=x.status.action)==null?void 0:S.url;if(!I)return;j();const l=us(I);if(l){n(l);return}window.location.href=I},B=b.length==0?"":b.map((x,I)=>t.jsx(as,{open:!0,autoHideDuration:6e3,onClose:()=>e(nn(I)),anchorOrigin:{vertical:"bottom",horizontal:"center"},children:t.jsx(K,{onClose:()=>e(nn(I)),severity:x.type,sx:{width:"100%"},children:x.message})},x.id)),Z=m.length===0?t.jsx(te,{disabled:!0,children:t.jsx(sn,{primary:"No notifications",primaryTypographyProps:{variant:"body2",color:"text.secondary"}})}):m.map(x=>{var I;return t.jsxs(te,{disableRipple:!0,sx:{alignItems:"flex-start",gap:1.5,maxWidth:420,minWidth:{xs:300,sm:380},py:1.5,whiteSpace:"normal"},children:[t.jsx(pr,{sx:{minWidth:32,pt:.25},children:ds(x)}),t.jsx(sn,{primary:x.spec.title,secondary:x.spec.message,primaryTypographyProps:{variant:"subtitle2",fontWeight:x.status.viewed?500:700},secondaryTypographyProps:{variant:"body2",color:"text.secondary",sx:{mt:.5}}}),((I=x.status.action)==null?void 0:I.url)&&t.jsx(_,{size:"small",variant:"outlined",onClick:l=>{l.stopPropagation(),Q(x)},sx:{flexShrink:0,mt:.25},children:"Open"})]},x.metadata.id)});return t.jsxs(R,{sx:{display:"flex",flexDirection:"column",minHeight:"100vh",bgcolor:"background.default"},children:[o&&t.jsxs(Xe,{maxWidth:"lg",sx:{display:"flex",justifyContent:"flex-end",alignItems:"center",gap:1,pt:{xs:1,sm:2}},children:[t.jsx(ir,{title:"Open notifications",children:t.jsx(Er,{id:"notifications-button",color:"inherit",size:"small",onClick:C,"aria-controls":u?"notifications-menu":void 0,"aria-haspopup":"true","aria-expanded":u?"true":void 0,"aria-label":"Open notifications",sx:{color:"text.secondary"},children:t.jsx(cr,{badgeContent:v,color:"warning",invisible:v===0,children:t.jsx(cs,{fontSize:"small"})})})}),t.jsxs(dn,{id:"notifications-menu",anchorEl:d,open:u,onClose:j,MenuListProps:{"aria-labelledby":"notifications-button"},PaperProps:{sx:{mt:1,maxHeight:480,borderRadius:w.radius.panel}},children:[t.jsxs(R,{sx:{px:2,py:1.25},children:[t.jsx(E,{variant:"subtitle1",component:"p",sx:{fontWeight:700},children:"Notifications"}),c==="failed"&&t.jsx(E,{variant:"body2",color:"error",children:P??"Could not load notifications"})]}),t.jsx(lr,{}),Z]}),t.jsx(_,{id:"account-button",onClick:s,color:"inherit",size:"small",endIcon:t.jsx(dr,{alt:o,src:"/assets/avatar.png",sx:{width:28,height:28,fontSize:14}}),"aria-controls":f?"account-menu":void 0,"aria-haspopup":"true","aria-expanded":f?"true":void 0,sx:{color:"text.secondary",minWidth:0,textTransform:"none"},children:t.jsx(E,{variant:"body2",component:"span",noWrap:!0,sx:{display:{xs:"none",sm:"inline"},maxWidth:260},children:o})}),t.jsxs(dn,{id:"account-menu",anchorEl:r,open:f,onClose:k,MenuListProps:{"aria-labelledby":"account-button"},children:[t.jsx(te,{disabled:!0,children:t.jsx(E,{variant:"body2",children:o})}),t.jsx(te,{onClick:h,children:"Logout"})]})]}),t.jsxs(R,{component:"main",sx:{flexGrow:1},children:[t.jsx(hr,{}),B]})]})};Qt.__docgenInfo={description:"Layout component for the application",methods:[],displayName:"Layout"};const Zt=()=>{const e=Ue(),n=Gt(),o=y(Bt),r=y(Ht),i=y(Ut),{cancelForm:d,connect:g,currentFormStep:f,formSubmitError:u,isConnecting:b,isSubmittingForm:m,submitForm:c}=Ar();p.useEffect(()=>{r==="idle"&&e($t())},[r,e]);const P=p.useCallback(a=>{n(`/connectors/${encodeURIComponent(a)}`)},[n]);let v;return r==="loading"?v=t.jsx(M,{container:!0,spacing:w.spacing.gridGap,children:[1,2,3,4].map(a=>t.jsx(M,{size:{xs:12,sm:6,md:4,lg:3},children:t.jsx(Xt,{})},a))}):r==="failed"?v=t.jsx(K,{severity:"error",children:i}):o.length===0?v=t.jsx(R,{sx:{textAlign:"center",py:w.spacing.pageY},children:t.jsx(E,{variant:"h6",color:"text.secondary",children:"No connectors available"})}):v=t.jsx(M,{container:!0,spacing:w.spacing.gridGap,children:o.map(a=>t.jsx(M,{size:{xs:12,sm:6,md:4,lg:3},children:t.jsx(Kt,{connector:a,onConnect:g,onDetails:P,isConnecting:b})},`${a.metadata.id}:${a.metadata.generation}`))}),t.jsxs(Xe,{sx:{py:w.spacing.pageY},children:[t.jsxs(R,{sx:{display:"flex",justifyContent:"space-between",alignItems:{xs:"flex-start",sm:"center"},flexDirection:{xs:"column",sm:"row"},gap:w.spacing.headerGap,mb:w.spacing.sectionGap},children:[t.jsx(E,{variant:"h4",component:"h1",children:"Available Connectors"}),t.jsxs(R,{sx:{display:"flex",alignItems:"center",gap:w.spacing.headerGap},children:[b&&t.jsxs(R,{sx:{display:"flex",alignItems:"center"},children:[t.jsx(ze,{size:24,sx:{mr:1}}),t.jsx(E,{variant:"body2",color:"text.secondary",children:"Connecting..."})]}),t.jsx(_,{component:_t,to:"/connections",startIcon:t.jsx(Pr,{}),sx:{alignSelf:{xs:"flex-start",sm:"center"}},children:"Back to Connections"})]})]}),v,t.jsx(Yt,{currentFormStep:f,formSubmitError:u,isSubmittingForm:m,onCancel:d,onSubmit:c})]})};Zt.__docgenInfo={description:"Component to display a list of available connectors",methods:[],displayName:"ConnectorList"};const eo=()=>{const e=Ue(),[n,o]=br(),r=y(zo),i=y(Fo),d=y(Oo),g=y($o),f=y(Bt),u=y(Ht),b=y(Ut),m=y(Bo),c=y(Ho),P=y(Uo),v=y(Vo),a=y(Go),s=y(_o),k=y(Wo),h=y(qo);p.useEffect(()=>{i==="idle"&&e(U()),u==="idle"&&e($t())},[i,u,e]),p.useEffect(()=>{const l=n.get("setup"),S=n.get("connectionId");l==="pending"&&S&&(e(tn(S)),n.delete("setup"),n.delete("connectionId"),o(n,{replace:!0}))},[n,o,e]),p.useEffect(()=>{if(!a)return;const l=window.setInterval(()=>{e(tn(a))},2e3);return()=>window.clearInterval(l)},[a,e]),p.useEffect(()=>{if(!h)return;e(U());const l=window.setTimeout(()=>{e(Ao())},3500);return()=>window.clearTimeout(l)},[e,h]);const C=p.useCallback((l,S)=>{const D=(c==null?void 0:c.stepId)??"";e(Po({connectionId:l,stepId:D,data:S,returnToUrl:window.location.href})).then(q=>{if(q.meta.requestStatus==="fulfilled"){const Y=q.payload;Te(Y)?window.location.href=Y.status.redirectUrl:on(Y)?e(U()):e(U())}})},[e,c]),j=p.useCallback(()=>{const l=c==null?void 0:c.connectionId,S=l?r.find(D=>D.metadata.id===l):void 0;S&&S.status.lifecycle.state===Ne.CONFIGURED&&e(Ro(S.metadata.id)),e(Lo())},[e,c,r]),Q=p.useCallback(()=>{s&&e(To({connectionId:s.connectionId,returnToUrl:window.location.href})).then(l=>{if(l.meta.requestStatus==="fulfilled"){const S=l.payload;Te(S)&&(window.location.href=S.status.redirectUrl)}})},[e,s]),B=p.useCallback(()=>{s&&e(Mo(s.connectionId)).then(()=>{e(No()),e(U())})},[e,s]),Z=p.useCallback(l=>{e(Do({connectorRef:or(l),returnToUrl:`${window.location.origin}/connections`})).then(S=>{if(S.meta.requestStatus==="fulfilled"){const D=S.payload;Te(D)?window.location.href=D.status.redirectUrl:on(D)&&e(U())}})},[e]),x=()=>u==="loading"||u==="idle"?t.jsx(M,{container:!0,spacing:w.spacing.gridGap,children:[1,2,3,4].map(l=>t.jsx(M,{size:{xs:12,sm:6,md:4,lg:3},children:t.jsx(Xt,{})},`connector-skeleton-${l}`))}):u==="failed"?t.jsx(K,{severity:"error",children:b}):f.length===0?t.jsx(R,{sx:{py:3},children:t.jsx(E,{color:"text.secondary",children:"No connectors are available right now."})}):t.jsx(M,{container:!0,spacing:w.spacing.gridGap,children:f.map(l=>t.jsx(M,{size:{xs:12,sm:6,md:4,lg:3},children:t.jsx(Kt,{connector:l,onConnect:Z,isConnecting:m})},`${l.metadata.id}:${l.metadata.generation}`))});let I;return i==="loading"?I=t.jsx(M,{container:!0,spacing:w.spacing.gridGap,children:[1,2,3,4].map(l=>t.jsx(M,{size:{xs:12,sm:6,md:4,lg:3},children:t.jsx(fr,{})},`connection-skeleton-${l}`))}):i==="failed"?I=t.jsx(K,{severity:"error",children:d}):r.length===0?I=t.jsxs(t.Fragment,{children:[t.jsxs(R,{sx:{border:1,borderColor:w.card.borderColor,borderRadius:w.radius.panel,bgcolor:w.card.surface,mb:w.spacing.sectionGap,p:w.spacing.panelPadding},children:[t.jsx(E,{variant:"h5",component:"h2",gutterBottom:!0,children:"Connect your first application"}),t.jsx(E,{color:"text.secondary",sx:{maxWidth:680},children:"Choose a connector below to create a connection. Once connected, it will appear here for ongoing setup, health, and management."}),m&&t.jsxs(R,{sx:{display:"flex",alignItems:"center",mt:3},children:[t.jsx(ze,{size:24,sx:{mr:1}}),t.jsx(E,{variant:"body2",color:"text.secondary",children:"Starting connection..."})]})]}),t.jsxs(R,{children:[t.jsx(E,{variant:"h6",component:"h2",sx:{mb:2},children:"Available connectors"}),x()]})]}):I=t.jsx(M,{container:!0,spacing:w.spacing.gridGap,children:r.map(l=>t.jsx(M,{size:{xs:12,sm:6,md:4,lg:3},children:t.jsx(gr,{connection:l,connector:g.find(S=>rr(S,l.spec.connectorRef)),highlightNew:l.metadata.id===h})},l.metadata.id))}),t.jsxs(Xe,{sx:{py:w.spacing.pageY},children:[t.jsxs(R,{sx:{display:"flex",justifyContent:"space-between",alignItems:{xs:"flex-start",sm:"center"},flexDirection:{xs:"column",sm:"row"},gap:w.spacing.headerGap,mb:w.spacing.sectionGap},children:[t.jsx(E,{variant:"h4",component:"h1",children:"Your Connections"}),r.length>0&&t.jsx(_,{variant:"contained",color:"primary",startIcon:t.jsx(ur,{}),component:_t,to:"/connectors",children:"Connect More"})]}),I,t.jsx(Yt,{currentFormStep:c,formSubmitError:v,isSubmittingForm:P,onCancel:j,onSubmit:C}),t.jsxs(un,{open:a!==null,maxWidth:"xs",fullWidth:!0,children:[t.jsx(pn,{sx:{pb:1},children:"Verifying connection"}),t.jsx(mn,{dividers:!0,children:t.jsxs(R,{sx:{display:"flex",flexDirection:"column",alignItems:"center",gap:w.spacing.headerGap,py:3},children:[t.jsx(is,{color:"primary",sx:{fontSize:40}}),t.jsxs(R,{sx:{textAlign:"center"},children:[t.jsx(E,{variant:"subtitle1",component:"p",children:"Checking credentials"}),t.jsx(E,{variant:"body2",color:"text.secondary",children:"AuthProxy is confirming that this connection can reach the provider."})]}),t.jsx(Kr,{sx:{width:"100%"}})]})})]}),t.jsxs(un,{open:s!==null,onClose:B,maxWidth:"sm",fullWidth:!0,children:[t.jsx(pn,{sx:{pb:1},children:t.jsxs(R,{sx:{display:"flex",alignItems:"center",gap:1},children:[t.jsx(Vt,{color:"error"}),t.jsx(E,{variant:"h6",component:"span",children:"Connection verification failed"})]})}),t.jsxs(mn,{dividers:!0,children:[t.jsxs(K,{severity:"error",sx:{mb:2},children:[t.jsx(Rr,{children:"Provider check failed"}),(s==null?void 0:s.message)??"Verification failed"]}),t.jsx(E,{variant:"body2",color:"text.secondary",children:s!=null&&s.canRetry?"Retry setup to run verification again. Cancel setup deletes this unfinished connection.":"Cancel setup to delete this unfinished connection, then start again from the connector."})]}),t.jsxs(Ir,{children:[t.jsx(_,{onClick:B,disabled:k,children:"Cancel setup"}),(s==null?void 0:s.canRetry)&&t.jsx(_,{onClick:Q,disabled:k,variant:"contained",startIcon:k?t.jsx(ze,{size:16}):void 0,children:k?"Retrying setup...":"Retry setup"})]})]})]})};eo.__docgenInfo={description:"Component to display a list of connections",methods:[],displayName:"ConnectionList"};const G=(e,n,o="#ffffff")=>{const r=e.split(/\s+/).map(d=>d[0]).join("").slice(0,2).toUpperCase(),i=`<svg xmlns="http://www.w3.org/2000/svg" width="280" height="140" viewBox="0 0 280 140" role="img" aria-label="${e} logo"><rect width="280" height="140" rx="8" fill="${n}"/><text x="50%" y="54%" text-anchor="middle" dominant-baseline="middle" fill="${o}" font-family="Inter, Arial, sans-serif" font-size="42" font-weight="700">${r}</text></svg>`;return`data:image/svg+xml,${encodeURIComponent(i)}`},z=[V({id:"google-drive",displayName:"Google Drive",description:"Have the agent track your work in Google Drive.",highlight:"Have the agent track your work in Google Drive.",logo:{publicUrl:G("Google Drive","#188038")},hasConfigure:!1}),V({id:"greenhouse",displayName:"Greenhouse",description:"This integration pushes candidates to greenhouse.",highlight:"This integration pushes candidates to greenhouse.",logo:{publicUrl:G("Greenhouse","#24a47f")},hasConfigure:!1}),V({id:"google-calendar",displayName:"Google Calendar",description:`Google Calendar lets agents coordinate scheduling work without needing direct access to your primary app.

![Calendar workflow preview](/calendar-workflow-preview.svg)

### What agents can do

| Capability | Supported |
| --- | --- |
| Find open time | Yes |
| Create and update events | Yes |
| Read attendee responses | Yes |
| Manage private event details | No |

Use this connector when the assistant should propose meeting times, create holds, or keep follow-up work attached to calendar events.`,highlight:"Coordinate meetings, availability, and follow-up from Google Calendar.",logo:{publicUrl:G("Google Calendar","#1a73e8")},hasConfigure:!0}),V({id:"gmail",displayName:"GMail",description:"Have the agent respond to your emails without you needing to be involved. Like magic.",highlight:"Have the agent respond to your emails without you needing to be involved. Like magic.",logo:{publicUrl:G("GMail","#d93025")},hasConfigure:!1}),V({id:"pipedrive",displayName:"pipedrive",description:"Allow our agent to handle your sales support.",highlight:"Allow our agent to handle your sales support.",logo:{publicUrl:G("pipedrive","#017a5e")},hasConfigure:!1}),V({id:"asana",displayName:"Asana",description:"Allow our agent organize your work.",highlight:"Allow our agent organize your work.",logo:{publicUrl:G("Asana","#f06a6a")},hasConfigure:!1})],O=(e,n={})=>ar({id:`cxn_${e.metadata.id}`,connector:e,...n}),ps=[O(z[0]),O(z[2],{healthState:Ve.UNHEALTHY}),O(z[5],{state:Ne.SETUP}),O(z[4],{state:Ne.DISABLED})],Qe={connectionId:"cxn_google-calendar",stepId:"select-calendar",stepTitle:"Select a Calendar",stepDescription:"Choose which Google Calendar the agent should manage.",currentStep:0,totalSteps:2,jsonSchema:{type:"object",required:["calendar_id"],properties:{calendar_id:{type:"string",title:"Calendar",enum:["primary","product","support"]}}},uiSchema:{type:"VerticalLayout",elements:[{type:"Control",scope:"#/properties/calendar_id"}]}},A={items:ps,status:"succeeded",error:null,initiatingConnection:!1,initiationError:null,disconnectingConnection:!1,disconnectionError:null,currentTaskId:null,currentFormStep:null,submittingForm:!1,formSubmitError:null,verifyingConnectionId:null,verifyError:null,retryingConnection:!1,recentlyCompletedConnectionId:null},no={items:[],status:"succeeded",error:null,markingViewed:!1};function ms({route:e,colorMode:n="light",connectorsState:o={items:z,status:"succeeded",error:null},connectionsState:r=A,notificationsState:i=no}){const d=p.useMemo(()=>tr(n),[n]),g=Yo({reducer:Ko({auth:nr,connectors:er,connections:Zo,notifications:Qo,toasts:Jo}),preloadedState:{auth:{actorId:"actor_storybook",status:"authenticated"},connectors:o,connections:r,notifications:i,toasts:{items:[]}}});return t.jsx(Xo,{store:g,children:t.jsxs(jr,{theme:d,children:[t.jsx($r,{enableColorScheme:!0}),t.jsx(xr,{children:t.jsx(an,{element:t.jsx(Qt,{}),children:t.jsx(an,{path:"*",element:e==="/connectors"?t.jsx(Zt,{}):e==="/connector-detail"?t.jsx(Lr,{connectorId:"google-calendar"}):t.jsx(eo,{})})})})]})})}const Bs={title:"Pages/Marketplace",component:ms,parameters:{layout:"fullscreen"}},Le={viewport:{defaultViewport:"marketplaceMobile"}},J={viewport:{defaultViewport:"marketplaceTablet"}},oe={args:{route:"/connectors"}},re={args:{route:"/connectors",colorMode:"dark"}},se={args:{route:"/connector-detail"}},ae={args:{route:"/connector-detail"},parameters:Le},ie={args:{route:"/connectors",connectorsState:{items:[],status:"loading",error:null}}},ce={args:{route:"/connections"}},le={args:{route:"/connections",colorMode:"dark"}},de={args:{route:"/connections"},parameters:Le},ue={args:{route:"/connections"},parameters:J},pe={args:{route:"/connections",connectionsState:{...A,items:[O(z[2],{healthState:Ve.UNHEALTHY})]}}},me={args:{route:"/connections",connectionsState:{...A,items:[O(z[2],{healthState:Ve.UNHEALTHY}),O(z[5],{setupStepId:"select-workspace"})]},notificationsState:{...no,items:[sr({id:"ntf_reauth",actionUrl:"/connections/cxn_google-calendar?action=reauth"})]}}},ge={args:{route:"/connections",connectionsState:{...A,items:[O(z[2]),O(z[0])]}}},fe={args:{route:"/connections",connectionsState:{...A,items:[]}}},he={args:{route:"/connections",connectionsState:{...A,items:[]}},parameters:Le},be={args:{route:"/connections",connectionsState:{...A,items:[]}},parameters:J},xe={args:{route:"/connections",connectorsState:{items:[],status:"loading",error:null},connectionsState:{...A,items:[]}}},Ce={args:{route:"/connectors"},parameters:Le},ye={args:{route:"/connectors"},parameters:J},ve={args:{route:"/connections",connectionsState:{...A,currentFormStep:Qe}}},Se={args:{route:"/connections",connectionsState:{...A,currentFormStep:Qe}},parameters:J},je={args:{route:"/connections",connectionsState:{...A,currentFormStep:Qe,submittingForm:!0}}},we={args:{route:"/connections",connectionsState:{...A,verifyingConnectionId:"cxn_google-calendar"}}},ke={args:{route:"/connections",connectionsState:{...A,verifyError:{connectionId:"cxn_google-calendar",message:"Calendar API rejected the saved credentials.",canRetry:!0}}}},Ie={args:{route:"/connections",connectionsState:{...A,verifyError:{connectionId:"cxn_google-calendar",message:"Calendar API rejected the saved credentials.",canRetry:!0}}},parameters:J},Ee={args:{route:"/connections",connectionsState:{...A,verifyError:{connectionId:"cxn_google-calendar",message:"Calendar API rejected the saved credentials.",canRetry:!0},retryingConnection:!0}}},Ae={args:{route:"/connections",connectionsState:{...A,verifyError:{connectionId:"cxn_google-calendar",message:"The provider rejected this setup and it cannot be retried.",canRetry:!1}}}};var fn,hn,bn;oe.parameters={...oe.parameters,docs:{...(fn=oe.parameters)==null?void 0:fn.docs,source:{originalSource:`{
  args: {
    route: '/connectors'
  }
}`,...(bn=(hn=oe.parameters)==null?void 0:hn.docs)==null?void 0:bn.source}}};var xn,Cn,yn;re.parameters={...re.parameters,docs:{...(xn=re.parameters)==null?void 0:xn.docs,source:{originalSource:`{
  args: {
    route: '/connectors',
    colorMode: 'dark'
  }
}`,...(yn=(Cn=re.parameters)==null?void 0:Cn.docs)==null?void 0:yn.source}}};var vn,Sn,jn;se.parameters={...se.parameters,docs:{...(vn=se.parameters)==null?void 0:vn.docs,source:{originalSource:`{
  args: {
    route: '/connector-detail'
  }
}`,...(jn=(Sn=se.parameters)==null?void 0:Sn.docs)==null?void 0:jn.source}}};var wn,kn,In;ae.parameters={...ae.parameters,docs:{...(wn=ae.parameters)==null?void 0:wn.docs,source:{originalSource:`{
  args: {
    route: '/connector-detail'
  },
  parameters: mobileViewport
}`,...(In=(kn=ae.parameters)==null?void 0:kn.docs)==null?void 0:In.source}}};var En,An,Pn;ie.parameters={...ie.parameters,docs:{...(En=ie.parameters)==null?void 0:En.docs,source:{originalSource:`{
  args: {
    route: '/connectors',
    connectorsState: {
      items: [],
      status: 'loading',
      error: null
    }
  }
}`,...(Pn=(An=ie.parameters)==null?void 0:An.docs)==null?void 0:Pn.source}}};var Rn,Ln,Tn;ce.parameters={...ce.parameters,docs:{...(Rn=ce.parameters)==null?void 0:Rn.docs,source:{originalSource:`{
  args: {
    route: '/connections'
  }
}`,...(Tn=(Ln=ce.parameters)==null?void 0:Ln.docs)==null?void 0:Tn.source}}};var Mn,Nn,Dn;le.parameters={...le.parameters,docs:{...(Mn=le.parameters)==null?void 0:Mn.docs,source:{originalSource:`{
  args: {
    route: '/connections',
    colorMode: 'dark'
  }
}`,...(Dn=(Nn=le.parameters)==null?void 0:Nn.docs)==null?void 0:Dn.source}}};var zn,Fn,On;de.parameters={...de.parameters,docs:{...(zn=de.parameters)==null?void 0:zn.docs,source:{originalSource:`{
  args: {
    route: '/connections'
  },
  parameters: mobileViewport
}`,...(On=(Fn=de.parameters)==null?void 0:Fn.docs)==null?void 0:On.source}}};var $n,Bn,Hn;ue.parameters={...ue.parameters,docs:{...($n=ue.parameters)==null?void 0:$n.docs,source:{originalSource:`{
  args: {
    route: '/connections'
  },
  parameters: tabletViewport
}`,...(Hn=(Bn=ue.parameters)==null?void 0:Bn.docs)==null?void 0:Hn.source}}};var Un,Vn,Gn;pe.parameters={...pe.parameters,docs:{...(Un=pe.parameters)==null?void 0:Un.docs,source:{originalSource:`{
  args: {
    route: '/connections',
    connectionsState: {
      ...baseConnectionsState,
      items: [connectionFor(connectors[2], {
        healthState: ConnectionHealthState.UNHEALTHY
      })]
    }
  }
}`,...(Gn=(Vn=pe.parameters)==null?void 0:Vn.docs)==null?void 0:Gn.source}}};var _n,Wn,qn;me.parameters={...me.parameters,docs:{...(_n=me.parameters)==null?void 0:_n.docs,source:{originalSource:`{
  args: {
    route: '/connections',
    connectionsState: {
      ...baseConnectionsState,
      items: [connectionFor(connectors[2], {
        healthState: ConnectionHealthState.UNHEALTHY
      }), connectionFor(connectors[5], {
        setupStepId: 'select-workspace'
      })]
    },
    notificationsState: {
      ...baseNotificationsState,
      items: [notificationFixture({
        id: 'ntf_reauth',
        actionUrl: '/connections/cxn_google-calendar?action=reauth'
      })]
    }
  }
}`,...(qn=(Wn=me.parameters)==null?void 0:Wn.docs)==null?void 0:qn.source}}};var Yn,Kn,Xn;ge.parameters={...ge.parameters,docs:{...(Yn=ge.parameters)==null?void 0:Yn.docs,source:{originalSource:`{
  args: {
    route: '/connections',
    connectionsState: {
      ...baseConnectionsState,
      items: [connectionFor(connectors[2]), connectionFor(connectors[0])]
    }
  }
}`,...(Xn=(Kn=ge.parameters)==null?void 0:Kn.docs)==null?void 0:Xn.source}}};var Jn,Qn,Zn;fe.parameters={...fe.parameters,docs:{...(Jn=fe.parameters)==null?void 0:Jn.docs,source:{originalSource:`{
  args: {
    route: '/connections',
    connectionsState: {
      ...baseConnectionsState,
      items: []
    }
  }
}`,...(Zn=(Qn=fe.parameters)==null?void 0:Qn.docs)==null?void 0:Zn.source}}};var et,nt,tt;he.parameters={...he.parameters,docs:{...(et=he.parameters)==null?void 0:et.docs,source:{originalSource:`{
  args: {
    route: '/connections',
    connectionsState: {
      ...baseConnectionsState,
      items: []
    }
  },
  parameters: mobileViewport
}`,...(tt=(nt=he.parameters)==null?void 0:nt.docs)==null?void 0:tt.source}}};var ot,rt,st;be.parameters={...be.parameters,docs:{...(ot=be.parameters)==null?void 0:ot.docs,source:{originalSource:`{
  args: {
    route: '/connections',
    connectionsState: {
      ...baseConnectionsState,
      items: []
    }
  },
  parameters: tabletViewport
}`,...(st=(rt=be.parameters)==null?void 0:rt.docs)==null?void 0:st.source}}};var at,it,ct;xe.parameters={...xe.parameters,docs:{...(at=xe.parameters)==null?void 0:at.docs,source:{originalSource:`{
  args: {
    route: '/connections',
    connectorsState: {
      items: [],
      status: 'loading',
      error: null
    },
    connectionsState: {
      ...baseConnectionsState,
      items: []
    }
  }
}`,...(ct=(it=xe.parameters)==null?void 0:it.docs)==null?void 0:ct.source}}};var lt,dt,ut;Ce.parameters={...Ce.parameters,docs:{...(lt=Ce.parameters)==null?void 0:lt.docs,source:{originalSource:`{
  args: {
    route: '/connectors'
  },
  parameters: mobileViewport
}`,...(ut=(dt=Ce.parameters)==null?void 0:dt.docs)==null?void 0:ut.source}}};var pt,mt,gt;ye.parameters={...ye.parameters,docs:{...(pt=ye.parameters)==null?void 0:pt.docs,source:{originalSource:`{
  args: {
    route: '/connectors'
  },
  parameters: tabletViewport
}`,...(gt=(mt=ye.parameters)==null?void 0:mt.docs)==null?void 0:gt.source}}};var ft,ht,bt;ve.parameters={...ve.parameters,docs:{...(ft=ve.parameters)==null?void 0:ft.docs,source:{originalSource:`{
  args: {
    route: '/connections',
    connectionsState: {
      ...baseConnectionsState,
      currentFormStep: setupStep
    }
  }
}`,...(bt=(ht=ve.parameters)==null?void 0:ht.docs)==null?void 0:bt.source}}};var xt,Ct,yt;Se.parameters={...Se.parameters,docs:{...(xt=Se.parameters)==null?void 0:xt.docs,source:{originalSource:`{
  args: {
    route: '/connections',
    connectionsState: {
      ...baseConnectionsState,
      currentFormStep: setupStep
    }
  },
  parameters: tabletViewport
}`,...(yt=(Ct=Se.parameters)==null?void 0:Ct.docs)==null?void 0:yt.source}}};var vt,St,jt;je.parameters={...je.parameters,docs:{...(vt=je.parameters)==null?void 0:vt.docs,source:{originalSource:`{
  args: {
    route: '/connections',
    connectionsState: {
      ...baseConnectionsState,
      currentFormStep: setupStep,
      submittingForm: true
    }
  }
}`,...(jt=(St=je.parameters)==null?void 0:St.docs)==null?void 0:jt.source}}};var wt,kt,It;we.parameters={...we.parameters,docs:{...(wt=we.parameters)==null?void 0:wt.docs,source:{originalSource:`{
  args: {
    route: '/connections',
    connectionsState: {
      ...baseConnectionsState,
      verifyingConnectionId: 'cxn_google-calendar'
    }
  }
}`,...(It=(kt=we.parameters)==null?void 0:kt.docs)==null?void 0:It.source}}};var Et,At,Pt;ke.parameters={...ke.parameters,docs:{...(Et=ke.parameters)==null?void 0:Et.docs,source:{originalSource:`{
  args: {
    route: '/connections',
    connectionsState: {
      ...baseConnectionsState,
      verifyError: {
        connectionId: 'cxn_google-calendar',
        message: 'Calendar API rejected the saved credentials.',
        canRetry: true
      }
    }
  }
}`,...(Pt=(At=ke.parameters)==null?void 0:At.docs)==null?void 0:Pt.source}}};var Rt,Lt,Tt;Ie.parameters={...Ie.parameters,docs:{...(Rt=Ie.parameters)==null?void 0:Rt.docs,source:{originalSource:`{
  args: {
    route: '/connections',
    connectionsState: {
      ...baseConnectionsState,
      verifyError: {
        connectionId: 'cxn_google-calendar',
        message: 'Calendar API rejected the saved credentials.',
        canRetry: true
      }
    }
  },
  parameters: tabletViewport
}`,...(Tt=(Lt=Ie.parameters)==null?void 0:Lt.docs)==null?void 0:Tt.source}}};var Mt,Nt,Dt;Ee.parameters={...Ee.parameters,docs:{...(Mt=Ee.parameters)==null?void 0:Mt.docs,source:{originalSource:`{
  args: {
    route: '/connections',
    connectionsState: {
      ...baseConnectionsState,
      verifyError: {
        connectionId: 'cxn_google-calendar',
        message: 'Calendar API rejected the saved credentials.',
        canRetry: true
      },
      retryingConnection: true
    }
  }
}`,...(Dt=(Nt=Ee.parameters)==null?void 0:Nt.docs)==null?void 0:Dt.source}}};var zt,Ft,Ot;Ae.parameters={...Ae.parameters,docs:{...(zt=Ae.parameters)==null?void 0:zt.docs,source:{originalSource:`{
  args: {
    route: '/connections',
    connectionsState: {
      ...baseConnectionsState,
      verifyError: {
        connectionId: 'cxn_google-calendar',
        message: 'The provider rejected this setup and it cannot be retried.',
        canRetry: false
      }
    }
  }
}`,...(Ot=(Ft=Ae.parameters)==null?void 0:Ft.docs)==null?void 0:Ot.source}}};const Hs=["AvailableConnectors","AvailableConnectorsDark","ConnectorOverview","ConnectorOverviewMobile","AvailableConnectorsLoading","ConnectionsPopulated","ConnectionsPopulatedDark","ConnectionsPopulatedMobile","ConnectionsPopulatedTablet","ConnectionsNeedsAttention","ConnectionsWithNotifications","ConnectionsHealthyActions","ConnectionsEmpty","ConnectionsEmptyMobile","ConnectionsEmptyTablet","ConnectionsEmptyLoadingConnectors","AvailableConnectorsMobile","AvailableConnectorsTablet","ConnectionSetupDialog","ConnectionSetupDialogTablet","ConnectionSetupSubmitting","VerifyingConnectionDialog","VerificationFailedDialog","VerificationFailedDialogTablet","VerificationRetryingDialog","VerificationFailedNoRetryDialog"];export{oe as AvailableConnectors,re as AvailableConnectorsDark,ie as AvailableConnectorsLoading,Ce as AvailableConnectorsMobile,ye as AvailableConnectorsTablet,ve as ConnectionSetupDialog,Se as ConnectionSetupDialogTablet,je as ConnectionSetupSubmitting,fe as ConnectionsEmpty,xe as ConnectionsEmptyLoadingConnectors,he as ConnectionsEmptyMobile,be as ConnectionsEmptyTablet,ge as ConnectionsHealthyActions,pe as ConnectionsNeedsAttention,ce as ConnectionsPopulated,le as ConnectionsPopulatedDark,de as ConnectionsPopulatedMobile,ue as ConnectionsPopulatedTablet,me as ConnectionsWithNotifications,se as ConnectorOverview,ae as ConnectorOverviewMobile,ke as VerificationFailedDialog,Ie as VerificationFailedDialogTablet,Ae as VerificationFailedNoRetryDialog,Ee as VerificationRetryingDialog,we as VerifyingConnectionDialog,Hs as __namedExportsOrder,Bs as default};
