/** The open local ports that the signed-in identity may see; none in a simulator that opens no ports. Not an AWS API. */
export async function openPorts(request, signal) {
  const response = await request('/_simulator/v1/local-ports', {signal});
  return response.ok ? (await response.json()).ports : [];
}
