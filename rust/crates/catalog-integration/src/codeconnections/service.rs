service! {
 name:"codeconnections",requires:&[],
 owns:|name:&str| name.starts_with("aws_catalog_")||name.starts_with("aws_cloudtrail_events"),
 capabilities:|_,actor,out|{if actor.console_scope.is_none(){out["services"]["catalog"]=crate::catalog::capabilities();}},
 before:None,
 handle:|sim,actor,request,db|{
 if !crate::catalog::owns(request){return Ok(None)}
 if actor.console_scope.is_some(){return Ok(Some(error(StatusCode::FORBIDDEN,"Forbidden")))}
 request.extensions_mut().insert(sim.connections.clone());
 let reply=crate::catalog::handle(db.get()?,&sim.host,&actor.selected,request).ok_or(())?;
 Ok(Some(reply))
 },
}
