import type { ClientFirewallRule } from '$lib/api/v2/clients/system_service_pb';

export type FirewallTool = 'nftables' | 'ufw' | 'firewalld';

export const firewallTools: { id: FirewallTool; label: string }[] = [
	{ id: 'nftables', label: 'nftables' },
	{ id: 'ufw', label: 'ufw' },
	{ id: 'firewalld', label: 'firewalld' }
];

// A private-network example; the reader replaces it with their own subnet.
export const exampleSubnet = '192.168.1.0/24';

/** "UDP 9761". */
export function ruleName(r: Pick<ClientFirewallRule, 'protocol' | 'port'>): string {
	return `${r.protocol.toUpperCase()} ${r.port}`;
}

/**
 * Commands that allow the rules from the local network only. They are
 * examples: the table, chain and zone names differ between setups.
 */
export function firewallCommands(
	tool: FirewallTool,
	rules: ClientFirewallRule[],
	subnet: string = exampleSubnet
): string {
	const lines: string[] = [];
	for (const r of rules) {
		const proto = r.protocol;
		switch (tool) {
			case 'nftables':
				lines.push(
					`sudo nft add rule inet filter input ip saddr ${subnet} ${proto} dport ${r.port} accept comment "woodhouse ${r.clientId}"`
				);
				break;
			case 'ufw':
				lines.push(`sudo ufw allow from ${subnet} to any port ${r.port} proto ${proto} comment 'woodhouse ${r.clientId}'`);
				break;
			case 'firewalld':
				lines.push(
					`sudo firewall-cmd --permanent --add-rich-rule='rule family="ipv4" source address="${subnet}" port port="${r.port}" protocol="${proto}" accept'`
				);
				break;
		}
	}
	if (tool === 'firewalld' && lines.length > 0) lines.push('sudo firewall-cmd --reload');
	return lines.join('\n');
}
