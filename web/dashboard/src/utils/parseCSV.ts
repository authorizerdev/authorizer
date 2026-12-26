import _flatten from 'lodash/flatten';
import { validateEmail } from '.';

interface DataTypes {
	value: string;
	isInvalid: boolean;
}

const parseCSV = (file: File, delimiter: string): Promise<DataTypes[]> => {
	return new Promise((resolve, reject) => {
		const reader = new FileReader();

		reader.onerror = () => {
			reader.abort();
			reject(new Error('Failed to read the selected file'));
		};

		reader.onload = (e: ProgressEvent<FileReader>) => {
			const lines = (e.target?.result as string).split('\n');
			let result = lines.map((line: string) => line.split(delimiter));
			const flattened = _flatten(result)
				.map((email) => email.trim())
				.filter(Boolean);
			resolve(
				flattened.map((email: string) => {
					return {
						value: email,
						isInvalid: !validateEmail(email),
					};
				}),
			);
		};

		reader.readAsText(file);
	});
};

export default parseCSV;
